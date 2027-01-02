use std::io;
use std::sync::{Arc, Condvar, Mutex};

use redb::{BackendError, Database, StorageBackend};

use crate::testutil::Rng;
use crate::view::db_err;
use crate::FlatStore;

/// Syncs wait while this exists.
pub struct Held(Disk);

impl Drop for Held {
    fn drop(&mut self) {
        self.0.state.lock().unwrap().hold = false;
        self.0.released.notify_all();
    }
}

#[derive(Clone, Debug)]
enum Op {
    SetLen(usize),
    Write(usize, Vec<u8>),
}

impl Op {
    fn apply(&self, image: &mut Vec<u8>) {
        match self {
            Op::SetLen(len) => image.resize(*len, 0),
            Op::Write(at, data) => {
                let end = at + data.len();
                if image.len() < end {
                    image.resize(end, 0);
                }
                image[*at..end].copy_from_slice(data);
            }
        }
    }
}

#[derive(Debug, Default)]
struct State {
    current: Vec<u8>,
    synced: Vec<u8>,
    unsynced: Vec<Op>,
    /// Operations left before the disk stops working.
    budget: Option<usize>,
    /// Whether syncs wait, as on a slow disk.
    hold: bool,
}

/// A disk in memory that can lose power: only synced writes are sure to
/// survive, and any of the others may.
#[derive(Clone, Debug, Default)]
pub struct Disk {
    state: Arc<Mutex<State>>,
    released: Arc<Condvar>,
}

impl Disk {
    /// Opens or creates a store on this disk, as `FlatStore::open` does on a
    /// file.
    pub fn open(&self, stores: &[&str]) -> nibiru_node_types::Result<FlatStore> {
        let db = Database::builder()
            .set_cache_size(1 << 20)
            .create_with_backend(self.clone())
            .map_err(db_err)?;
        FlatStore::from_db(db, stores)
    }

    /// Makes every write and sync after the next `ops` fail.
    pub fn fail_after(&self, ops: usize) {
        self.state.lock().unwrap().budget = Some(ops);
    }

    /// Makes every sync wait until the result is dropped, also by a failing
    /// test, which would otherwise wait for the sync forever.
    pub fn hold_syncs(&self) -> Held {
        self.state.lock().unwrap().hold = true;
        Held(self.clone())
    }

    /// The disk as it might be found after losing power now.
    pub fn after_power_loss(&self, rng: &mut Rng) -> Disk {
        let state = self.state.lock().unwrap();
        let mut image = state.synced.clone();
        for op in &state.unsynced {
            match (rng.below(3), op) {
                (0, _) => {}
                (1, Op::Write(at, data)) => {
                    // A torn write: some sectors arrived.
                    for (i, sector) in data.chunks(512).enumerate() {
                        if rng.below(2) == 0 {
                            Op::Write(at + i * 512, sector.to_vec())
                                .apply(&mut image);
                        }
                    }
                }
                (_, op) => op.apply(&mut image),
            }
        }
        let state = State {
            current: image.clone(),
            synced: image,
            ..State::default()
        };
        Disk {
            state: Arc::new(Mutex::new(state)),
            ..Disk::default()
        }
    }

    fn change(&self, op: Op) -> Result<(), BackendError> {
        let mut state = self.state.lock().unwrap();
        state.spend()?;
        op.apply(&mut state.current);
        state.unsynced.push(op);
        Ok(())
    }
}

impl State {
    fn spend(&mut self) -> Result<(), BackendError> {
        if let Some(left) = &mut self.budget {
            if *left == 0 {
                return Err(io::Error::other("power lost").into());
            }
            *left -= 1;
        }
        Ok(())
    }
}

impl StorageBackend for Disk {
    fn len(&self) -> Result<u64, BackendError> {
        Ok(self.state.lock().unwrap().current.len() as u64)
    }

    fn read(&self, offset: u64, out: &mut [u8]) -> Result<(), BackendError> {
        let state = self.state.lock().unwrap();
        let at = offset as usize;
        let data = state
            .current
            .get(at..at + out.len())
            .ok_or_else(|| io::Error::from(io::ErrorKind::UnexpectedEof))?;
        out.copy_from_slice(data);
        Ok(())
    }

    fn set_len(&self, len: u64) -> Result<(), BackendError> {
        self.change(Op::SetLen(len as usize))
    }

    fn sync_data(&self) -> Result<(), BackendError> {
        let state = self.state.lock().unwrap();
        let mut state = self.released.wait_while(state, |s| s.hold).unwrap();
        state.spend()?;
        let ops = std::mem::take(&mut state.unsynced);
        for op in ops {
            op.apply(&mut state.synced);
        }
        Ok(())
    }

    fn write(&self, offset: u64, data: &[u8]) -> Result<(), BackendError> {
        self.change(Op::Write(offset as usize, data.to_vec()))
    }
}
