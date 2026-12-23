use std::collections::{BTreeMap, BTreeSet, HashSet};

use nibiru_bft_p2p::NodeId;
use nibiru_bft_types::Bytes;

/// Snapshots that one peer may offer.
pub(crate) const PER_PEER: usize = 10;

#[derive(Clone, Debug, PartialEq, Eq, Hash, PartialOrd, Ord)]
pub(crate) struct Snapshot {
    pub height: u64,
    pub format: u32,
    pub chunks: u32,
    pub hash: Bytes,
    pub metadata: Bytes,
}

/// The snapshots on offer, and who offers them.
#[derive(Default)]
pub(crate) struct Pool {
    offers: BTreeMap<Snapshot, BTreeSet<NodeId>>,
    rejected: HashSet<Snapshot>,
    rejected_formats: HashSet<u32>,
    rejected_peers: HashSet<NodeId>,
}

impl Pool {
    pub fn add(&mut self, peer: NodeId, snapshot: Snapshot) {
        let offered = self.offers.values().filter(|p| p.contains(&peer));
        if self.rejected.contains(&snapshot)
            || self.rejected_formats.contains(&snapshot.format)
            || self.rejected_peers.contains(&peer)
            || offered.count() >= PER_PEER
        {
            return;
        }
        self.offers.entry(snapshot).or_default().insert(peer);
    }

    /// The highest, then the newest format, then the one with most peers.
    pub fn best(&self) -> Option<Snapshot> {
        self.offers
            .iter()
            .max_by_key(|(s, peers)| (s.height, s.format, peers.len()))
            .map(|(snapshot, _)| snapshot.clone())
    }

    pub fn peers(&self, snapshot: &Snapshot) -> Vec<NodeId> {
        self.offers
            .get(snapshot)
            .into_iter()
            .flatten()
            .copied()
            .collect()
    }

    pub fn reject(&mut self, snapshot: Snapshot) {
        self.offers.remove(&snapshot);
        self.rejected.insert(snapshot);
    }

    pub fn reject_format(&mut self, format: u32) {
        self.offers.retain(|s, _| s.format != format);
        self.rejected_formats.insert(format);
    }

    pub fn reject_peer(&mut self, peer: NodeId) {
        self.remove_peer(peer);
        self.rejected_peers.insert(peer);
    }

    pub fn remove_peer(&mut self, peer: NodeId) {
        self.offers.retain(|_, peers| {
            peers.remove(&peer);
            !peers.is_empty()
        });
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const A: NodeId = NodeId([1; 20]);
    const B: NodeId = NodeId([2; 20]);

    fn snapshot(height: u64, format: u32, hash: &'static str) -> Snapshot {
        Snapshot {
            height,
            format,
            chunks: 1,
            hash: hash.into(),
            metadata: Bytes::new(),
        }
    }

    #[test]
    fn prefers_height_then_format_then_peers() {
        let mut pool = Pool::default();
        let in_order = [
            snapshot(3, 1, "b"),
            snapshot(2, 2, "a"),
            snapshot(2, 1, "a"),
            snapshot(2, 1, "b"),
        ];
        for s in in_order.iter().rev() {
            pool.add(A, s.clone());
        }
        pool.add(B, snapshot(2, 1, "a"));
        for s in in_order {
            assert_eq!(pool.best(), Some(s.clone()));
            pool.reject(s.clone());
            pool.add(B, s);
        }
        assert_eq!(pool.best(), None);
    }

    #[test]
    fn forgets_what_was_rejected_or_has_no_peer_left() {
        let mut pool = Pool::default();
        let (one, two) = (snapshot(1, 1, "a"), snapshot(2, 2, "a"));
        for (peer, s) in [(A, &one), (B, &one), (A, &two)] {
            pool.add(peer, s.clone());
        }
        assert_eq!(pool.peers(&one), [A, B]);
        pool.remove_peer(A);
        assert_eq!(pool.best(), Some(one.clone()));
        assert!(pool.peers(&two).is_empty());

        pool.add(A, two.clone());
        pool.reject_format(2);
        pool.add(B, two);
        assert_eq!(pool.best(), Some(one.clone()));

        pool.reject_peer(A);
        pool.reject_peer(B);
        pool.add(B, one);
        assert_eq!(pool.best(), None);
    }

    #[test]
    fn limits_the_offers_of_a_peer() {
        let mut pool = Pool::default();
        for height in 1..=PER_PEER as u64 + 1 {
            pool.add(A, snapshot(height, 1, "a"));
        }
        assert_eq!(pool.best(), Some(snapshot(PER_PEER as u64, 1, "a")));
        pool.add(B, snapshot(11, 1, "a"));
        assert_eq!(pool.best(), Some(snapshot(11, 1, "a")));
    }
}
