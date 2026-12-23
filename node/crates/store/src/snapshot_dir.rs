use std::fs::{self, File};
use std::io::{self, Read, Write};
use std::path::{Path, PathBuf};

use nibiru_node_types::{Error, Result};
use nibiru_std::proto::cosmos::base::snapshots::v1beta1 as pb;
use prost::Message;
use sha2::{Digest, Sha256};

use crate::snapshot::{export, invalid, ItemReader, ItemWriter, FORMAT};
use crate::view::db_err;
use crate::{FlatStore, View};

pub use pb::{Metadata, Snapshot};

/// The chunk size of every node, which state sync expects to agree.
const CHUNK_SIZE: usize = 10_000_000;
const INFO: &str = "snapshot";

/// Snapshots on disk, one folder per height, for state sync to list and serve.
pub struct Snapshots {
    dir: PathBuf,
    pub(crate) chunk_size: usize,
}

impl Snapshots {
    pub fn open(dir: impl Into<PathBuf>) -> Result<Self> {
        let dir = dir.into();
        fs::create_dir_all(&dir).map_err(db_err)?;
        Ok(Self {
            dir,
            chunk_size: CHUNK_SIZE,
        })
    }

    /// Writes a snapshot of the view's height. `extensions` adds what the
    /// state refers to but does not hold, such as contract code.
    pub fn create(
        &self,
        view: &View,
        extensions: impl FnOnce(&mut ItemWriter<ChunkWriter>) -> Result<()>,
    ) -> Result<Snapshot> {
        let staging = self.staging("create")?;
        let mut items =
            ItemWriter::new(ChunkWriter::new(&staging, self.chunk_size));
        export(view, &mut items)?;
        extensions(&mut items)?;
        let (hash, chunk_hashes) = items.finish()?.finish().map_err(db_err)?;
        let snapshot = Snapshot {
            height: view.height(),
            format: FORMAT,
            chunks: chunk_hashes.len() as u32,
            hash: hash.into(),
            metadata: Some(Metadata { chunk_hashes }),
        };
        publish(&self.dir, &staging, &snapshot)?;
        Ok(snapshot)
    }

    /// Every complete snapshot, newest first.
    pub fn list(&self) -> Result<Vec<Snapshot>> {
        let mut out = Vec::new();
        for height in self.heights()? {
            out.extend(self.info(height)?);
        }
        Ok(out)
    }

    /// `None` if a prune removed the snapshot after its height was listed.
    pub(crate) fn info(&self, height: u64) -> Result<Option<Snapshot>> {
        match fs::read(self.dir.join(height.to_string()).join(INFO)) {
            Ok(bytes) => Snapshot::decode(&bytes[..]).map(Some).map_err(db_err),
            Err(e) if e.kind() == io::ErrorKind::NotFound => Ok(None),
            Err(e) => Err(db_err(e)),
        }
    }

    /// One chunk, or `None` if this node does not have it.
    pub fn load_chunk(
        &self,
        height: u64,
        format: u32,
        chunk: u32,
    ) -> Result<Option<Vec<u8>>> {
        if format != FORMAT {
            return Ok(None);
        }
        match fs::read(chunk_path(&self.dir.join(height.to_string()), chunk)) {
            Ok(bytes) => Ok(Some(bytes)),
            Err(e) if e.kind() == io::ErrorKind::NotFound => Ok(None),
            Err(e) => Err(db_err(e)),
        }
    }

    /// Deletes all but the newest `keep` snapshots. 0 keeps all, as Go's
    /// `snapshot-keep-recent` does.
    pub fn prune(&self, keep: usize) -> Result<()> {
        if keep == 0 {
            return Ok(());
        }
        for height in self.heights()?.into_iter().skip(keep) {
            // Renamed first, so that a crash cannot leave half a snapshot listed.
            let gone = self.staging("prune")?;
            fs::rename(self.dir.join(height.to_string()), gone.join("old"))
                .map_err(db_err)?;
            fs::remove_dir_all(gone).map_err(db_err)?;
        }
        Ok(())
    }

    /// Starts restoring an offered snapshot, replacing an unfinished restore.
    pub fn restore(&self, snapshot: Snapshot) -> Result<Restore> {
        if snapshot.format != FORMAT {
            return Err(Error::Unsupported(format!(
                "snapshot format {}",
                snapshot.format
            )));
        }
        let hashes = snapshot
            .metadata
            .as_ref()
            .map_or(0, |m| m.chunk_hashes.len());
        if snapshot.height == 0
            || hashes == 0
            || hashes != snapshot.chunks as usize
        {
            return Err(invalid(format!(
                "height {}, {} chunks and {hashes} chunk hashes",
                snapshot.height, snapshot.chunks
            )));
        }
        let staging = self.staging("restore")?;
        Ok(Restore {
            dir: self.dir.clone(),
            staging,
            snapshot,
            received: 0,
        })
    }

    fn heights(&self) -> Result<Vec<u64>> {
        let mut heights = Vec::new();
        for entry in fs::read_dir(&self.dir).map_err(db_err)? {
            let name = entry.map_err(db_err)?.file_name();
            heights.extend(name.to_str().and_then(|n| n.parse::<u64>().ok()));
        }
        heights.sort_by(|a, b| b.cmp(a));
        Ok(heights)
    }

    /// An empty folder that is not listed as a snapshot.
    fn staging(&self, name: &str) -> Result<PathBuf> {
        let path = self.dir.join(format!("{name}.tmp"));
        match fs::remove_dir_all(&path) {
            Err(e) if e.kind() != io::ErrorKind::NotFound => {
                return Err(db_err(e))
            }
            _ => fs::create_dir(&path).map_err(db_err)?,
        }
        Ok(path)
    }
}

/// Makes a complete staging folder a listed snapshot of `dir`.
fn publish(dir: &Path, staging: &Path, snapshot: &Snapshot) -> Result<()> {
    let publish = || {
        let mut info = File::create(staging.join(INFO))?;
        info.write_all(&snapshot.encode_to_vec())?;
        info.sync_all()?;
        File::open(staging)?.sync_all()?;
        let path = dir.join(snapshot.height.to_string());
        if path.exists() {
            fs::remove_dir_all(&path)?;
        }
        fs::rename(staging, path)?;
        File::open(dir)?.sync_all()
    };
    publish().map_err(db_err)
}

/// A snapshot whose chunks are arriving.
pub struct Restore {
    dir: PathBuf,
    staging: PathBuf,
    snapshot: Snapshot,
    received: u32,
}

impl Restore {
    /// Takes the next chunk in order. Returns whether it was the last. A chunk
    /// with a wrong hash is refused and can be sent again.
    pub fn add_chunk(&mut self, bytes: &[u8]) -> Result<bool> {
        let hashes = &self
            .snapshot
            .metadata
            .as_ref()
            .expect("checked")
            .chunk_hashes;
        let want = hashes
            .get(self.received as usize)
            .ok_or_else(|| invalid("already has every chunk"))?;
        if Sha256::digest(bytes)[..] != want[..] {
            return Err(invalid(format!(
                "chunk {} has a wrong hash",
                self.received
            )));
        }
        let mut file = File::create(chunk_path(&self.staging, self.received))
            .map_err(db_err)?;
        file.write_all(bytes)
            .and_then(|()| file.sync_all())
            .map_err(db_err)?;
        self.received += 1;
        Ok(self.received == self.snapshot.chunks)
    }

    /// Restores `store` once every chunk arrived, and keeps the snapshot to
    /// serve it to others. See [`FlatStore::restore`].
    pub fn finish(
        self,
        store: &FlatStore,
        app_hash: [u8; 32],
        extensions: impl FnOnce(&mut ItemReader<ChunkReader>) -> Result<()>,
    ) -> Result<()> {
        if self.received != self.snapshot.chunks {
            return Err(invalid(format!(
                "only {} chunks arrived",
                self.received
            )));
        }
        let chunks = ChunkReader {
            dir: self.staging.clone(),
            next: 0,
            open: None,
        };
        let mut items = ItemReader::new(chunks);
        store.restore(self.snapshot.height, app_hash, &mut items, extensions)?;
        // The store is complete, so the node can go on without serving this.
        if let Err(e) = publish(&self.dir, &self.staging, &self.snapshot) {
            let height = self.snapshot.height;
            eprintln!("restored snapshot of height {height} was not kept: {e}");
        }
        Ok(())
    }
}

fn chunk_path(dir: &Path, chunk: u32) -> PathBuf {
    dir.join(chunk.to_string())
}

/// Splits a stream into files of one size.
pub struct ChunkWriter {
    dir: PathBuf,
    size: usize,
    /// The open chunk with its length and hash so far.
    open: Option<(File, usize, Sha256)>,
    whole: Sha256,
    hashes: Vec<prost::bytes::Bytes>,
}

impl ChunkWriter {
    fn new(dir: &Path, size: usize) -> Self {
        let (whole, hashes) = (Sha256::new(), Vec::new());
        Self {
            dir: dir.into(),
            size,
            open: None,
            whole,
            hashes,
        }
    }

    fn close(&mut self) -> io::Result<()> {
        if let Some((file, _, hash)) = self.open.take() {
            file.sync_all()?;
            self.hashes.push(hash.finalize().to_vec().into());
        }
        Ok(())
    }

    /// The hash of the whole stream and of each chunk.
    fn finish(mut self) -> io::Result<(Vec<u8>, Vec<prost::bytes::Bytes>)> {
        self.close()?;
        Ok((self.whole.finalize().to_vec(), self.hashes))
    }
}

impl Write for ChunkWriter {
    fn write(&mut self, data: &[u8]) -> io::Result<usize> {
        if self
            .open
            .as_ref()
            .is_some_and(|(_, len, _)| *len == self.size)
        {
            self.close()?;
        }
        if self.open.is_none() {
            let file =
                File::create(chunk_path(&self.dir, self.hashes.len() as u32))?;
            self.open = Some((file, 0, Sha256::new()));
        }
        let (file, len, hash) = self.open.as_mut().expect("opened above");
        let n = file.write(&data[..data.len().min(self.size - *len)])?;
        *len += n;
        hash.update(&data[..n]);
        self.whole.update(&data[..n]);
        Ok(n)
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

/// Reads the chunk files of a folder as one stream.
pub struct ChunkReader {
    dir: PathBuf,
    next: u32,
    open: Option<File>,
}

impl Read for ChunkReader {
    fn read(&mut self, out: &mut [u8]) -> io::Result<usize> {
        loop {
            if let Some(file) = &mut self.open {
                let n = file.read(out)?;
                if n > 0 || out.is_empty() {
                    return Ok(n);
                }
            }
            match File::open(chunk_path(&self.dir, self.next)) {
                Ok(file) => self.open = Some(file),
                Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(0),
                Err(e) => return Err(e),
            }
            self.next += 1;
        }
    }
}
