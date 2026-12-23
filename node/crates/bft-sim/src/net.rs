//! The simulated clock, event queue and links between nodes.

use std::cmp::Reverse;
use std::collections::BinaryHeap;

use crate::rng::Rng;

/// Milliseconds since the start of the run.
pub type Millis = u64;

/// Events ordered by time, then by the order they were scheduled.
pub struct Queue<E> {
    now: Millis,
    next_seq: u64,
    heap: BinaryHeap<Reverse<Entry<E>>>,
}

struct Entry<E> {
    at: Millis,
    seq: u64,
    event: E,
}

impl<E> PartialEq for Entry<E> {
    fn eq(&self, other: &Self) -> bool {
        (self.at, self.seq) == (other.at, other.seq)
    }
}
impl<E> Eq for Entry<E> {}
impl<E> PartialOrd for Entry<E> {
    fn partial_cmp(&self, other: &Self) -> Option<std::cmp::Ordering> {
        Some(self.cmp(other))
    }
}
impl<E> Ord for Entry<E> {
    fn cmp(&self, other: &Self) -> std::cmp::Ordering {
        (self.at, self.seq).cmp(&(other.at, other.seq))
    }
}

impl<E> Default for Queue<E> {
    fn default() -> Self {
        Self {
            now: 0,
            next_seq: 0,
            heap: BinaryHeap::new(),
        }
    }
}

impl<E> Queue<E> {
    pub fn now(&self) -> Millis {
        self.now
    }

    pub fn push(&mut self, delay: Millis, event: E) {
        let entry = Entry {
            at: self.now + delay,
            seq: self.next_seq,
            event,
        };
        self.next_seq += 1;
        self.heap.push(Reverse(entry));
    }

    /// Takes the next event and moves the clock to it.
    pub fn pop(&mut self) -> Option<E> {
        let Reverse(entry) = self.heap.pop()?;
        self.now = entry.at;
        Some(entry.event)
    }
}

/// How links behave until the network heals.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct LinkFaults {
    pub min_delay: Millis,
    pub max_delay: Millis,
    pub loss_per_mille: u64,
    pub duplicate_per_mille: u64,
}

impl LinkFaults {
    pub const HEALTHY: Self = Self {
        min_delay: 1,
        max_delay: 20,
        loss_per_mille: 0,
        duplicate_per_mille: 0,
    };
}

/// Which nodes can reach each other, and how well.
pub struct Links {
    pub faults: LinkFaults,
    /// Nodes talk only within their own group.
    groups: Vec<u8>,
    rng: Rng,
}

impl Links {
    pub fn new(nodes: usize, faults: LinkFaults, rng: Rng) -> Self {
        Self {
            faults,
            groups: vec![0; nodes],
            rng,
        }
    }

    /// Puts every node in one of two groups at random.
    pub fn partition(&mut self) {
        for group in &mut self.groups {
            *group = self.rng.range(0, 2) as u8;
        }
    }

    pub fn join(&mut self) {
        self.groups.fill(0);
    }

    pub fn connected(&self, from: usize, to: usize) -> bool {
        self.groups[from] == self.groups[to]
    }

    /// Delays of the copies that arrive: none when lost, two when duplicated.
    pub fn deliveries(&mut self, from: usize, to: usize) -> Vec<Millis> {
        if !self.connected(from, to)
            || self.rng.chance(self.faults.loss_per_mille)
        {
            return Vec::new();
        }
        let copies =
            1 + usize::from(self.rng.chance(self.faults.duplicate_per_mille));
        let LinkFaults {
            min_delay,
            max_delay,
            ..
        } = self.faults;
        (0..copies)
            .map(|_| self.rng.range(min_delay, max_delay + 1))
            .collect()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn queue_orders_by_time_then_insertion() {
        let mut queue = Queue::default();
        queue.push(5, 'c');
        queue.push(1, 'a');
        queue.push(1, 'b');
        let order: Vec<_> = std::iter::from_fn(|| queue.pop()).collect();
        assert_eq!(order, ['a', 'b', 'c']);
        assert_eq!(queue.now(), 5);
    }

    #[test]
    fn partition_blocks_and_join_restores() {
        let mut links = Links::new(8, LinkFaults::HEALTHY, Rng::new(3));
        links.partition();
        let cut = (0..8)
            .flat_map(|a| (0..8).map(move |b| (a, b)))
            .find(|&(a, b)| !links.connected(a, b))
            .expect("seed 3 splits the nodes");
        assert!(links.deliveries(cut.0, cut.1).is_empty());
        links.join();
        assert_eq!(links.deliveries(cut.0, cut.1).len(), 1);
    }

    #[test]
    fn total_loss_delivers_nothing() {
        let faults = LinkFaults {
            loss_per_mille: 1000,
            ..LinkFaults::HEALTHY
        };
        let mut links = Links::new(2, faults, Rng::new(1));
        assert!((0..100).all(|_| links.deliveries(0, 1).is_empty()));
    }
}
