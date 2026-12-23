//! Snapshots for state sync: the store's records, and after them the code of
//! the contracts, as Go's x/wasm writes it.

use std::collections::HashSet;
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::sync::Arc;

use flate2::{read::GzDecoder, write::GzEncoder, Compression};
use nibiru_node_abci::SnapshotAdapter;
use nibiru_node_store::snapshot::{Item, ItemReader, ItemWriter};
use nibiru_node_store::FlatStore;
use nibiru_node_types::{Error, KvRead, Result, StateStore};
use nibiru_node_wasm_host::{keys, proto::CodeInfo, WasmHost};
use nibiru_std::proto::cosmos::base::snapshots::v1beta1::{
    SnapshotExtensionMeta, SnapshotExtensionPayload,
};
use prost::Message;
use sha2::{Digest, Sha256};

/// The format of both extensions of the Go node.
const FORMAT: u32 = 1;
const CONTRACTS: &str = "wasm";
/// Code of IBC light clients, which this node does not run.
const LIGHT_CLIENTS: &str = "08-wasm";

/// The largest code that a snapshot may hold, as large as its largest item.
const MAX_CODE: u64 = 64_000_000;

pub(crate) struct NodeSnapshots {
    pub adapter: Arc<SnapshotAdapter>,
    /// Blocks between two snapshots. 0 takes none.
    pub interval: u64,
    pub keep: usize,
}

impl NodeSnapshots {
    /// Starts a snapshot if one is due after the block of this height.
    pub fn after_block(&self, store: &FlatStore, code_dir: &Path) -> Result<()> {
        let view = store.latest()?;
        if self.interval == 0 || view.height() % self.interval != 0 {
            return Ok(());
        }
        let hashes = code_hashes(&view)?;
        let dir = code_dir.to_path_buf();
        self.adapter
            .create_in_background(view, self.keep, move |out| {
                write_codes(&dir, &hashes, out)
            });
        Ok(())
    }
}

/// The checksums of the stored codes, each once, in the order of the codes.
fn code_hashes(state: &dyn KvRead) -> Result<Vec<Vec<u8>>> {
    let (first, last) = (keys::code(0), keys::code(u64::MAX));
    let mut seen = HashSet::new();
    let mut hashes = vec![];
    for row in state.range(Some(&first), Some(&last), false)? {
        let info = CodeInfo::decode(&row?.1[..])
            .map_err(|e| Error::Store(format!("corrupt code record: {e}")))?;
        if seen.insert(info.code_hash.clone()) {
            hashes.push(info.code_hash);
        }
    }
    Ok(hashes)
}

/// shortcut: this is where the Wasm host keeps the code. Use its `code(hash)`
/// once it has that.
pub(crate) fn code_dir(wasm_dir: &Path) -> PathBuf {
    wasm_dir.join("state/wasm")
}

fn code_file(dir: &Path, hash: &[u8]) -> PathBuf {
    dir.join(format!("{}.wasm", hex::encode(hash)))
}

/// Fails if a contract could not run because its code is not here.
pub(crate) fn check_codes(dir: &Path, state: &dyn KvRead) -> Result<()> {
    for hash in code_hashes(state)? {
        if !code_file(dir, &hash).is_file() {
            let hash = hex::encode(hash);
            return Err(Error::Store(format!("no Wasm code {hash}")));
        }
    }
    Ok(())
}

fn write_codes<W: Write>(
    dir: &Path,
    hashes: &[Vec<u8>],
    out: &mut ItemWriter<W>,
) -> Result<()> {
    let failed = |e: std::io::Error| Error::Store(format!("Wasm code: {e}"));
    out.write(Item::Extension(SnapshotExtensionMeta {
        name: CONTRACTS.into(),
        format: FORMAT,
    }))?;
    for hash in hashes {
        let code = std::fs::read(code_file(dir, hash)).map_err(failed)?;
        if Sha256::digest(&code)[..] != hash[..] {
            let hash = hex::encode(hash);
            return Err(Error::Store(format!("corrupt Wasm code {hash}")));
        }
        let mut zip = GzEncoder::new(vec![], Compression::default());
        zip.write_all(&code).map_err(failed)?;
        let payload = zip.finish().map_err(failed)?.into();
        let payload = SnapshotExtensionPayload { payload };
        out.write(Item::ExtensionPayload(payload))?;
    }
    Ok(())
}

/// Saves the codes of a snapshot. The app hash does not cover them, so the
/// caller compares them with the records afterwards.
pub(crate) fn read_codes<R: Read>(
    wasm: &WasmHost,
    items: &mut ItemReader<R>,
) -> Result<()> {
    let invalid = |e: String| Error::Invalid(format!("snapshot's code: {e}"));
    loop {
        match items.next_item()? {
            Some(Item::Extension(m)) if m.format == FORMAT => {
                match &m.name[..] {
                    CONTRACTS => break,
                    LIGHT_CLIENTS if items.next_payload()?.is_none() => {}
                    name => return Err(invalid(format!("of {name}"))),
                }
            }
            Some(_) => return Err(invalid("unknown item or format".into())),
            None => return Err(invalid("missing".into())),
        }
    }
    while let Some(payload) = items.next_payload()? {
        let mut code = vec![];
        GzDecoder::new(&payload[..])
            .take(MAX_CODE + 1)
            .read_to_end(&mut code)
            .map_err(|e| invalid(e.to_string()))?;
        if code.len() as u64 > MAX_CODE {
            return Err(invalid("too large".into()));
        }
        wasm.restore_code(&code).map_err(|e| match e {
            nibiru_node_wasm_host::Error::Store(e) => Error::Store(e),
            e => invalid(e.to_string()),
        })?;
    }
    Ok(())
}
