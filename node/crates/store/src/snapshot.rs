//! Snapshots of the live state, in the item stream of the Go flat store's
//! format 4: per store in name order a Store item, also when it is empty, then
//! its KV items in key order, then extension items. Each item is a
//! length-delimited `SnapshotItem`, and the stream is zlib compressed.
//!
//! Go and Rust restore each other's snapshots. Their compressed bytes differ,
//! so state sync sees two different snapshots of one height.

use std::io::{BufReader, Read, Write};

use flate2::read::ZlibDecoder;
use flate2::write::ZlibEncoder;
use flate2::Compression;
use nibiru_node_commitment::Builder;
use nibiru_node_types::{Error, KvRead, Result};
use nibiru_std::proto::cosmos::base::snapshots::v1beta1 as pb;
use prost::Message;

pub use pb::snapshot_item::Item;

use crate::store::read_commit_info;
use crate::view::db_err;
use crate::{Scoped, View};

pub const FORMAT: u32 = 4;

/// The largest item Go accepts.
const MAX_ITEM: u64 = 64_000_000;

/// Marks an error as the snapshot's fault rather than this node's.
pub(crate) fn invalid(e: impl std::fmt::Display) -> Error {
    Error::Invalid(format!("snapshot: {e}"))
}

pub struct ItemWriter<W: Write>(ZlibEncoder<W>);

impl<W: Write> ItemWriter<W> {
    pub fn new(out: W) -> Self {
        Self(ZlibEncoder::new(out, Compression::default()))
    }

    pub fn write(&mut self, item: Item) -> Result<()> {
        let item = pb::SnapshotItem { item: Some(item) };
        self.0
            .write_all(&item.encode_length_delimited_to_vec())
            .map_err(db_err)
    }

    pub fn finish(self) -> Result<W> {
        self.0.finish().map_err(db_err)
    }
}

pub struct ItemReader<R: Read> {
    input: BufReader<ZlibDecoder<R>>,
    peeked: Option<Item>,
}

impl<R: Read> ItemReader<R> {
    pub fn new(input: R) -> Self {
        Self {
            input: BufReader::new(ZlibDecoder::new(input)),
            peeked: None,
        }
    }

    /// The next item, or `None` at the end of a complete stream.
    pub fn next_item(&mut self) -> Result<Option<Item>> {
        if let Some(item) = self.peeked.take() {
            return Ok(Some(item));
        }
        let Some(len) = self.item_len()? else {
            return Ok(None);
        };
        let mut body = vec![0; len];
        self.input.read_exact(&mut body).map_err(invalid)?;
        let item = pb::SnapshotItem::decode(&body[..]).map_err(invalid)?.item;
        item.map(Some).ok_or_else(|| invalid("unknown item"))
    }

    /// Reads the payloads of the current extension until its end.
    pub fn next_payload(&mut self) -> Result<Option<Vec<u8>>> {
        match self.next_item()? {
            Some(Item::ExtensionPayload(p)) => Ok(Some(p.payload.to_vec())),
            other => {
                self.peeked = other;
                Ok(None)
            }
        }
    }

    fn item_len(&mut self) -> Result<Option<usize>> {
        let mut len = 0u64;
        for i in 0..5 {
            let mut byte = [0];
            if self.input.read(&mut byte).map_err(invalid)? == 0 {
                return if i == 0 {
                    Ok(None)
                } else {
                    Err(invalid("truncated item"))
                };
            }
            len |= u64::from(byte[0] & 0x7F) << (7 * i);
            if byte[0] < 0x80 {
                if len > MAX_ITEM {
                    break;
                }
                return Ok(Some(len as usize));
            }
        }
        Err(invalid("item is too large"))
    }

    /// Reads the record part of the stream, passing every record on, and
    /// returns each store's summary. Stops before the first extension.
    pub(crate) fn records(
        &mut self,
        mut record: impl FnMut(&str, &[u8], &[u8]) -> Result<()>,
    ) -> Result<Vec<Builder>> {
        let mut stores: Vec<Builder> = Vec::new();
        loop {
            match self.next_item()? {
                Some(Item::Store(s)) => {
                    let after = stores.last().map_or("", |b| b.store());
                    if &s.name[..] <= after {
                        return Err(invalid(format!(
                            "store {:?} after {after:?}",
                            s.name
                        )));
                    }
                    stores.push(Builder::new(&s.name));
                }
                Some(Item::Kv(kv)) => {
                    let store = stores
                        .last_mut()
                        .ok_or_else(|| invalid("record before a store"))?;
                    record(store.store(), &kv.key, &kv.value)?;
                    store
                        .add(kv.key.into(), kv.value.into())
                        .map_err(invalid)?;
                }
                Some(item @ Item::Extension(_)) => {
                    self.peeked = Some(item);
                    return Ok(stores);
                }
                None => return Ok(stores),
                Some(_) => return Err(invalid("unexpected item")),
            }
        }
    }
}

/// Writes every record at the view's height. Extension items may follow. The
/// output must be discarded on an error, which includes records that do not
/// match the committed checksums.
pub fn export<W: Write>(view: &View, out: &mut ItemWriter<W>) -> Result<()> {
    for info in read_commit_info(&view.table, view.height)?.store_infos {
        out.write(Item::Store(pb::SnapshotStoreItem {
            name: info.name.clone(),
        }))?;
        let mut sum = Builder::new(&info.name);
        for record in Scoped::new(view, &info.name).range(None, None, false)? {
            let (key, value) = record?;
            out.write(Item::Kv(pb::SnapshotKvItem {
                key: key.clone().into(),
                value: value.clone().into(),
            }))?;
            sum.add(key, value).map_err(db_err)?;
        }
        if sum.finish().checksum()[..] != info.commit_id.hash {
            return Err(Error::Store(format!(
                "store {:?} does not match its checksum at height {}",
                info.name, view.height
            )));
        }
    }
    Ok(())
}

#[cfg(test)]
#[path = "snapshot_test.rs"]
mod tests;
