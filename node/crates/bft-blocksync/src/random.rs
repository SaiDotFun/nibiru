//! A clock with events, and links that delay and lose messages. A seed always
//! gives the same run.

use std::collections::BTreeMap;

/// Milliseconds since the start of the run.
pub type Millis = u64;

/// SplitMix64.
pub struct Rng(u64);

impl Rng {
    pub fn new(seed: u64) -> Self {
        Self(seed)
    }

    pub fn next(&mut self) -> u64 {
        self.0 = self.0.wrapping_add(0x9e37_79b9_7f4a_7c15);
        let mut z = self.0;
        z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
        z ^ (z >> 31)
    }

    /// A value in `[low, high)`.
    pub fn range(&mut self, low: u64, high: u64) -> u64 {
        low + self.next() % (high - low)
    }
}

pub struct Queue<E> {
    now: Millis,
    pushed: u64,
    /// By time, then by the order they were pushed.
    events: BTreeMap<(Millis, u64), E>,
}

impl<E> Queue<E> {
    pub fn new() -> Self {
        Self {
            now: 0,
            pushed: 0,
            events: BTreeMap::new(),
        }
    }

    pub fn now(&self) -> Millis {
        self.now
    }

    pub fn push(&mut self, delay: Millis, event: E) {
        self.pushed += 1;
        self.events.insert((self.now + delay, self.pushed), event);
    }

    /// Takes the next event and moves the clock to it.
    pub fn pop(&mut self) -> Option<E> {
        let ((at, _), event) = self.events.pop_first()?;
        self.now = at;
        Some(event)
    }
}

pub struct Links {
    pub max_delay: Millis,
    pub loss_per_mille: u64,
    pub rng: Rng,
}

impl Links {
    /// The delay of a message, or `None` if it is lost.
    pub fn delay(&mut self) -> Option<Millis> {
        if self.rng.range(0, 1000) < self.loss_per_mille {
            return None;
        }
        // Unused. Without it, every seed would be another run than the one that
        // found a fault.
        self.rng.next();
        Some(self.rng.range(5, self.max_delay + 1))
    }
}
