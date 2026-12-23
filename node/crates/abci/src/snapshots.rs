use crate::abci::{
    response_apply_snapshot_chunk::Result as Applied,
    response_offer_snapshot::Result as Offered, RequestApplySnapshotChunk,
    RequestLoadSnapshotChunk, RequestOfferSnapshot, ResponseApplySnapshotChunk,
    ResponseListSnapshots, ResponseLoadSnapshotChunk, ResponseOfferSnapshot,
    Snapshot as AbciSnapshot,
};
use nibiru_node_store::snapshot::{ItemReader, ItemWriter};
use nibiru_node_store::{
    ChunkReader, ChunkWriter, FlatStore, Metadata, Restore, Snapshot, Snapshots,
};
use nibiru_node_types::{Error, Result, StateStore};
use prost::Message;
use std::path::PathBuf;
use std::sync::{Arc, Mutex, TryLockError};
use std::thread;

/// Answers the snapshot connection of an [`Application`](crate::Application)
/// whose state is a [`FlatStore`], and writes the snapshots it serves.
///
/// Peers trigger these calls, so a failure is logged and answered. It never
/// becomes an error, which would stop consensus.
pub struct SnapshotAdapter {
    snapshots: Snapshots,
    /// The restore in progress and the trusted app hash that it must reach.
    restore: Mutex<Option<(Restore, [u8; 32])>>,
    /// Held while a snapshot is written.
    creating: Mutex<()>,
}

impl SnapshotAdapter {
    /// Opens the folder that holds the snapshots.
    pub fn open(dir: impl Into<PathBuf>) -> Result<Self> {
        Ok(Self {
            snapshots: Snapshots::open(dir)?,
            restore: Mutex::default(),
            creating: Mutex::default(),
        })
    }

    /// Writes a snapshot of the store's last block on a thread of its own and
    /// then keeps only the newest `keep`. Skips it when an earlier one is still
    /// being written. A failure is only logged, because the block is already
    /// saved. `extensions` adds what the state refers to but does not hold,
    /// such as contract code.
    pub fn create_in_background(
        self: &Arc<Self>,
        store: &Arc<FlatStore>,
        keep: usize,
        extensions: impl FnOnce(&mut ItemWriter<ChunkWriter>) -> Result<()>
            + Send
            + 'static,
    ) {
        let view = match store.latest() {
            Ok(view) => view,
            Err(err) => return eprintln!("abci: no snapshot: {err}"),
        };
        let (this, store) = (self.clone(), store.clone());
        let write = move || {
            let height = view.height();
            let _creating = match this.creating.try_lock() {
                Ok(guard) => guard,
                Err(TryLockError::Poisoned(err)) => err.into_inner(),
                Err(TryLockError::WouldBlock) => {
                    return eprintln!("abci: snapshot of height {height} skipped: the last one is not done");
                }
            };
            // A crash must not leave a snapshot of a block that the store lost.
            let written = store
                .sync()
                .and_then(|()| this.snapshots.create(&view, extensions))
                .and_then(|_| this.snapshots.prune(keep));
            if let Err(err) = written {
                eprintln!("abci: snapshot of height {height} failed: {err}");
            }
        };
        let thread = thread::Builder::new().name("snapshot".into());
        if let Err(err) = thread.spawn(write) {
            eprintln!("abci: no thread for a snapshot: {err}");
        }
    }

    pub fn list(&self) -> ResponseListSnapshots {
        let snapshots = self.snapshots.list().unwrap_or_else(|err| {
            eprintln!("abci: listing snapshots failed: {err}");
            vec![]
        });
        let snapshots = snapshots.into_iter().map(|s| AbciSnapshot {
            height: s.height,
            format: s.format,
            chunks: s.chunks,
            hash: s.hash,
            metadata: s.metadata.unwrap_or_default().encode_to_vec().into(),
        });
        ResponseListSnapshots {
            snapshots: snapshots.collect(),
        }
    }

    /// An empty chunk tells the peer that this node does not have it.
    pub fn load_chunk(
        &self,
        request: RequestLoadSnapshotChunk,
    ) -> ResponseLoadSnapshotChunk {
        let RequestLoadSnapshotChunk {
            height,
            format,
            chunk,
        } = request;
        let chunk = self.snapshots.load_chunk(height, format, chunk).unwrap_or_else(|err| {
            eprintln!("abci: loading chunk {chunk} of height {height} failed: {err}");
            None
        });
        ResponseLoadSnapshotChunk {
            chunk: chunk.unwrap_or_default().into(),
        }
    }

    /// Starts restoring into `store`, which must be empty. Consensus has
    /// checked the request's app hash with its light client.
    pub fn offer(
        &self,
        request: RequestOfferSnapshot,
        store: &FlatStore,
    ) -> ResponseOfferSnapshot {
        let result = match self.start(request, store) {
            Ok(()) => Offered::Accept,
            Err(err) => {
                eprintln!("abci: snapshot refused: {err}");
                match err {
                    Error::Invalid(_) => Offered::Reject,
                    Error::Unsupported(_) => Offered::RejectFormat,
                    _ => Offered::Abort,
                }
            }
        };
        ResponseOfferSnapshot {
            result: result.into(),
        }
    }

    fn start(
        &self,
        request: RequestOfferSnapshot,
        store: &FlatStore,
    ) -> Result<()> {
        if store.height() != 0 {
            return Err(Error::Store(format!(
                "the store is at height {}",
                store.height()
            )));
        }
        let invalid =
            |what: &str| Error::Invalid(format!("snapshot offer: {what}"));
        let offered = request.snapshot.ok_or_else(|| invalid("no snapshot"))?;
        let app_hash = request.app_hash[..]
            .try_into()
            .map_err(|_| invalid("bad app hash"))?;
        let metadata = Metadata::decode(offered.metadata)
            .map_err(|_| invalid("bad metadata"))?;
        let restore = self.snapshots.restore(Snapshot {
            height: offered.height,
            format: offered.format,
            chunks: offered.chunks,
            hash: offered.hash,
            metadata: Some(metadata),
        })?;
        *self.restore.lock().unwrap() = Some((restore, app_hash));
        Ok(())
    }

    /// Takes the next chunk. The last one fills `store`, whose height and app
    /// hash are then those of the snapshot. `extensions` reads what
    /// [`create_in_background`](Self::create_in_background) added, and must
    /// check it, because the app hash covers only the records.
    pub fn apply_chunk(
        &self,
        request: RequestApplySnapshotChunk,
        store: &FlatStore,
        extensions: impl FnOnce(&mut ItemReader<ChunkReader>) -> Result<()>,
    ) -> ResponseApplySnapshotChunk {
        let mut current = self.restore.lock().unwrap();
        let answer = |result: Applied| ResponseApplySnapshotChunk {
            result: result.into(),
            ..Default::default()
        };
        let Some((restore, _)) = current.as_mut() else {
            eprintln!(
                "abci: snapshot chunk {} without a restore",
                request.index
            );
            return answer(Applied::Abort);
        };
        let (err, snapshot_fault) = match restore.add_chunk(&request.chunk) {
            Ok(false) => return answer(Applied::Accept),
            Ok(true) => {
                let (restore, app_hash) = current.take().expect("matched above");
                match restore.finish(store, app_hash, extensions) {
                    Ok(()) => return answer(Applied::Accept),
                    Err(err) => (err, answer(Applied::RejectSnapshot)),
                }
            }
            Err(err) => {
                let retry = ResponseApplySnapshotChunk {
                    result: Applied::Retry.into(),
                    refetch_chunks: vec![request.index],
                    reject_senders: vec![request.sender],
                };
                (err, retry)
            }
        };
        eprintln!("abci: snapshot chunk {} failed: {err}", request.index);
        match err {
            Error::Invalid(_) => snapshot_fault,
            // A fault of this node, such as a full disk, which no peer can fix.
            _ => answer(Applied::Abort),
        }
    }
}

#[cfg(test)]
#[path = "snapshots_test.rs"]
mod tests;
