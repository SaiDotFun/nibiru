use std::num::NonZero;
use std::thread;

const PREFIX: &[u8] = b"nibiru/state/v1";
const LANES: usize = 1024;

/// Length of a persisted summary in bytes.
pub const SIZE: usize = 2 * LANES;

/// Below this many changes per thread, starting threads costs more than it
/// saves.
const MIN_CHANGES_PER_THREAD: usize = 128;

/// The LtHash of one store's live records: the sum over records of 1024 u16
/// lanes from BLAKE3. The default is the summary of an empty store.
///
/// A summary cannot detect a record added twice, or a removal of one that was
/// never added. Callers must supply the committed old values.
#[derive(Clone, PartialEq, Eq)]
pub struct Summary([u16; LANES]);

/// One key's net change. `None` is absence.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Change {
    pub key: Vec<u8>,
    pub old: Option<Vec<u8>>,
    pub new: Option<Vec<u8>>,
}

impl Default for Summary {
    fn default() -> Self {
        Self([0; LANES])
    }
}

impl std::fmt::Debug for Summary {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "Summary({})", blake3::Hash::from(self.checksum()))
    }
}

impl Summary {
    pub fn from_bytes(bytes: &[u8; SIZE]) -> Self {
        let mut lanes = [0; LANES];
        for (lane, b) in lanes.iter_mut().zip(bytes.chunks_exact(2)) {
            *lane = u16::from_le_bytes([b[0], b[1]]);
        }
        Self(lanes)
    }

    pub fn to_bytes(&self) -> [u8; SIZE] {
        let mut out = [0; SIZE];
        for (b, lane) in out.chunks_exact_mut(2).zip(self.0) {
            b.copy_from_slice(&lane.to_le_bytes());
        }
        out
    }

    /// The store's hash in the commit info.
    pub fn checksum(&self) -> [u8; 32] {
        blake3::hash(&self.to_bytes()).into()
    }

    pub fn add(&mut self, store: &str, key: &[u8], value: &[u8]) {
        self.merge(&record(store, key, value));
    }

    pub fn remove(&mut self, store: &str, key: &[u8], value: &[u8]) {
        for (a, b) in self.0.iter_mut().zip(record(store, key, value).0) {
            *a = a.wrapping_sub(b);
        }
    }

    /// Adds the records of `other`, which must not overlap with those here.
    pub fn merge(&mut self, other: &Summary) {
        for (a, b) in self.0.iter_mut().zip(&other.0) {
            *a = a.wrapping_add(*b);
        }
    }

    /// Replaces each change's old record with its new one, on several threads
    /// when there are many. The result does not depend on the split.
    pub fn apply(&mut self, store: &str, changes: &[Change]) {
        let threads = thread::available_parallelism()
            .map_or(1, NonZero::get)
            .min(changes.len() / MIN_CHANGES_PER_THREAD);
        if threads <= 1 {
            return self.apply_serial(store, changes);
        }
        thread::scope(|scope| {
            let parts: Vec<_> = changes
                .chunks(changes.len().div_ceil(threads))
                .map(|part| {
                    scope.spawn(move || {
                        let mut sum = Summary::default();
                        sum.apply_serial(store, part);
                        sum
                    })
                })
                .collect();
            for part in parts {
                self.merge(&part.join().expect("hashing does not panic"));
            }
        });
    }

    fn apply_serial(&mut self, store: &str, changes: &[Change]) {
        for c in changes {
            if let Some(old) = &c.old {
                self.remove(store, &c.key, old);
            }
            if let Some(new) = &c.new {
                self.add(store, &c.key, new);
            }
        }
    }
}

/// Computes a summary from all of a store's records in ascending key order, for
/// a restore or a full check.
pub struct Builder {
    store: String,
    sum: Summary,
    /// Records not yet hashed, collected so that threads can share the work.
    pending: Vec<Change>,
    last: Option<Vec<u8>>,
}

/// A key was not greater than the one before it.
#[derive(Debug, thiserror::Error)]
#[error("a key in store {store:?} is repeated or out of order")]
pub struct OutOfOrder {
    store: String,
}

impl Builder {
    pub fn new(store: &str) -> Self {
        let (sum, pending) = (Summary::default(), Vec::new());
        Self {
            store: store.into(),
            sum,
            pending,
            last: None,
        }
    }

    pub fn store(&self) -> &str {
        &self.store
    }

    pub fn add(
        &mut self,
        key: Vec<u8>,
        value: Vec<u8>,
    ) -> Result<(), OutOfOrder> {
        let last = self.pending.last().map(|c| &c.key).or(self.last.as_ref());
        if last.is_some_and(|last| *last >= key) {
            return Err(OutOfOrder {
                store: self.store.clone(),
            });
        }
        self.pending.push(Change {
            key,
            old: None,
            new: Some(value),
        });
        if self.pending.len() == 16 * MIN_CHANGES_PER_THREAD {
            self.flush();
        }
        Ok(())
    }

    pub fn finish(mut self) -> Summary {
        self.flush();
        self.sum
    }

    fn flush(&mut self) {
        self.sum.apply(&self.store, &self.pending);
        self.last = self.pending.pop().map(|c| c.key).or(self.last.take());
        self.pending.clear();
    }
}

/// The summary of a single record.
fn record(store: &str, key: &[u8], value: &[u8]) -> Summary {
    let mut hash = blake3::Hasher::new();
    hash.update(PREFIX);
    for part in [store.as_bytes(), key, value] {
        hash.update(&(part.len() as u64).to_be_bytes());
        hash.update(part);
    }
    let mut out = [0; SIZE];
    hash.finalize_xof().fill(&mut out);
    Summary::from_bytes(&out)
}

#[cfg(test)]
#[path = "lthash_test.rs"]
mod tests;
