use std::collections::{BTreeMap, HashMap};

pub(crate) type Key = [u8; 32];

/// The hashes of the last transactions seen, so that the application checks
/// each only once. Forgets the one that was seen longest ago.
pub(crate) struct Seen {
    size: usize,
    /// When each was last seen, and the reverse.
    at: HashMap<Key, u64>,
    order: BTreeMap<u64, Key>,
    next: u64,
}

impl Seen {
    /// With size 0, every transaction is new.
    pub fn new(size: usize) -> Self {
        Self {
            size,
            at: HashMap::new(),
            order: BTreeMap::new(),
            next: 0,
        }
    }

    /// Returns whether it is new.
    pub fn insert(&mut self, key: Key) -> bool {
        if self.size == 0 {
            return true;
        }
        let last = self.at.insert(key, self.next);
        self.order.insert(self.next, key);
        self.next += 1;
        if let Some(last) = last {
            self.order.remove(&last);
        } else if self.at.len() > self.size {
            if let Some((_, oldest)) = self.order.pop_first() {
                self.at.remove(&oldest);
            }
        }
        last.is_none()
    }

    pub fn remove(&mut self, key: &Key) {
        if let Some(at) = self.at.remove(key) {
            self.order.remove(&at);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn forgets_what_was_seen_longest_ago() {
        let mut seen = Seen::new(2);
        let [a, b, c] = [[1; 32], [2; 32], [3; 32]];
        assert!(seen.insert(a) && seen.insert(b));
        assert!(!seen.insert(a));
        assert!(seen.insert(c));
        // `b` went, because `a` was seen again after it.
        assert!(!seen.insert(a) && seen.insert(b));
        seen.remove(&b);
        assert!(seen.insert(b));
        assert_eq!((seen.at.len(), seen.order.len()), (2, 2));
    }

    #[test]
    fn size_zero_remembers_nothing() {
        let mut seen = Seen::new(0);
        assert!(seen.insert([1; 32]) && seen.insert([1; 32]));
    }
}
