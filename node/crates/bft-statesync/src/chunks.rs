use std::collections::{BTreeMap, BTreeSet};
use std::time::{Duration, Instant};

use nibiru_bft_p2p::NodeId;
use nibiru_bft_types::Bytes;

/// A chunk and who sent it.
pub(crate) type Chunk = (NodeId, Bytes);

/// Which chunks of one snapshot to ask for, and those that wait for the
/// application.
///
/// shortcut: chunks stay in memory, so a snapshot that the application wants to
/// start again is fetched again. Go keeps all chunks on disk until the end.
pub(crate) struct Chunks {
    count: u32,
    /// Not applied yet.
    todo: BTreeSet<u32>,
    asked: BTreeMap<u32, Instant>,
    fetched: BTreeMap<u32, Chunk>,
}

impl Chunks {
    pub fn new(count: u32) -> Self {
        Self {
            count,
            todo: (0..count).collect(),
            asked: BTreeMap::new(),
            fetched: BTreeMap::new(),
        }
    }

    /// The chunks to ask for now, among the next `window` to apply. Each is due
    /// again after `retry`.
    pub fn due(
        &mut self,
        now: Instant,
        window: usize,
        retry: Duration,
    ) -> Vec<u32> {
        let due: Vec<u32> = self
            .todo
            .iter()
            .take(window)
            .copied()
            .filter(|i| !self.fetched.contains_key(i))
            .filter(|i| self.asked.get(i).map_or(true, |t| now >= *t + retry))
            .collect();
        self.asked.extend(due.iter().map(|i| (*i, now)));
        due
    }

    /// Keeps a chunk if it was asked for.
    pub fn add(&mut self, index: u32, chunk: Chunk) {
        if self.asked.remove(&index).is_some() {
            self.fetched.insert(index, chunk);
        }
    }

    /// The next chunk to apply, or `None` after the last one.
    pub fn next(&self) -> Option<u32> {
        self.todo.first().copied()
    }

    /// Takes a chunk to apply it, if it has arrived.
    pub fn take(&mut self, index: u32) -> Option<Chunk> {
        let chunk = self.fetched.remove(&index)?;
        self.todo.remove(&index);
        Some(chunk)
    }

    /// Puts back a chunk to apply it again.
    pub fn retry(&mut self, index: u32, chunk: Chunk) {
        self.todo.insert(index);
        self.fetched.insert(index, chunk);
    }

    pub fn refetch(&mut self, index: u32) {
        if index < self.count {
            self.fetched.remove(&index);
            self.asked.remove(&index);
            self.todo.insert(index);
        }
    }

    /// Drops what this peer sent and nobody has applied.
    pub fn discard_from(&mut self, peer: NodeId) {
        self.fetched.retain(|_, (sender, _)| *sender != peer);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const A: NodeId = NodeId([1; 20]);
    const B: NodeId = NodeId([2; 20]);
    const RETRY: Duration = Duration::from_secs(10);

    #[test]
    fn asks_within_the_window_and_again_in_time() {
        let start = Instant::now();
        let mut chunks = Chunks::new(4);
        assert_eq!(chunks.due(start, 2, RETRY), [0, 1]);
        assert!(chunks.due(start, 2, RETRY).is_empty());
        // Nobody asked for these.
        chunks.add(2, (A, "x".into()));
        chunks.add(9, (A, "x".into()));
        chunks.add(1, (A, "1".into()));
        assert_eq!(chunks.due(start + RETRY, 2, RETRY), [0]);
        assert_eq!(chunks.take(0), None);
        chunks.add(0, (B, "0".into()));
        chunks.add(0, (A, "late".into()));

        assert_eq!(chunks.next(), Some(0));
        assert_eq!(chunks.take(0), Some((B, "0".into())));
        assert_eq!(chunks.due(start, 2, RETRY), [2]);
        assert_eq!(chunks.take(1), Some((A, "1".into())));
        assert_eq!(chunks.due(start, 2, RETRY), [3]);
        for i in [2, 3] {
            chunks.add(i, (A, "x".into()));
            chunks.take(i).unwrap();
        }
        assert_eq!(chunks.next(), None);
    }

    #[test]
    fn goes_back_for_chunks() {
        let now = Instant::now();
        let mut chunks = Chunks::new(3);
        chunks.due(now, 3, RETRY);
        for (i, peer) in [(0, A), (1, A), (2, B)] {
            chunks.add(i, (peer, "x".into()));
        }
        let first = chunks.take(0).unwrap();
        chunks.retry(0, first.clone());
        assert!(chunks.due(now, 3, RETRY).is_empty());
        assert_eq!(chunks.take(0), Some(first));

        chunks.discard_from(A);
        chunks.refetch(0);
        chunks.refetch(3); // does not exist
        assert_eq!(chunks.next(), Some(0));
        assert_eq!(chunks.due(now, 3, RETRY), [0, 1]);
    }
}
