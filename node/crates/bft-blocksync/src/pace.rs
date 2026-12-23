//! Tells when syncing no longer gains on the chain. Port of Go's
//! `SyncTracker`. It trusts only the local clock and the times of verified
//! blocks, which a faulty peer cannot forge.

use std::collections::VecDeque;
use std::time::Duration;

const INTERVALS: usize = 10;

pub(crate) struct Pace {
    /// With no block for this long, syncing has ended.
    timeout: Duration,
    last: Option<Applied>,
    /// The latest times between two blocks, in nanoseconds.
    intervals: VecDeque<i128>,
}

struct Applied {
    at: Duration,
    block_time: i128,
    /// Wall clock minus block time, in nanoseconds.
    age: i128,
}

impl Pace {
    pub fn new(timeout: Duration) -> Self {
        Self {
            timeout,
            last: None,
            intervals: VecDeque::new(),
        }
    }

    /// `block_time` and `wall` are Unix nanoseconds. `now` is monotonic.
    pub fn applied(&mut self, now: Duration, block_time: i128, wall: i128) {
        if let Some(last) = &self.last {
            if block_time > last.block_time {
                self.intervals.push_back(block_time - last.block_time);
            }
            if self.intervals.len() > INTERVALS {
                self.intervals.pop_front();
            }
        }
        self.last = Some(Applied {
            at: now,
            block_time,
            age: wall - block_time,
        });
    }

    /// False until a block was applied.
    pub fn caught_up(&self, now: Duration) -> bool {
        let Some(last) = &self.last else {
            return false;
        };
        let waited = now.saturating_sub(last.at).as_nanos() as f64;
        let timeout = self.timeout.as_nanos() as f64;
        // One long pause of the chain must not pass for its usual pace.
        if self.intervals.len() < 3 {
            return waited >= timeout;
        }
        let interval = self.intervals.iter().sum::<i128>() as f64
            / self.intervals.len() as f64;
        let age = last.age as f64 + waited;
        if age > interval * 100.0 {
            return waited >= timeout.max(age / 100.0);
        }
        // From 0.6 of an interval at the tip to the timeout 100 blocks behind.
        let behind = (age / (interval * 100.0)).clamp(0.0, 1.0);
        let near = interval * 0.6;
        waited >= near + behind * (timeout - near)
    }
}

/// The cases of Go's `sync_tracker_test.go`.
#[cfg(test)]
mod tests {
    use super::*;

    /// Applies (block time, clock) pairs and asks at `now`, in milliseconds.
    fn caught_up(timeout: u64, blocks: &[(i128, u64)], now: u64) -> bool {
        let mut pace = Pace::new(Duration::from_millis(timeout));
        for &(block_time, at) in blocks {
            let wall = i128::from(at) * 1_000_000;
            pace.applied(
                Duration::from_millis(at),
                block_time * 1_000_000,
                wall,
            );
        }
        pace.caught_up(Duration::from_millis(now))
    }

    #[test]
    fn one_block_waits_for_the_timeout() {
        assert!(!caught_up(1000, &[(0, 0)], 500));
        assert!(caught_up(1000, &[(0, 0)], 1000));
        assert!(caught_up(0, &[(0, 0)], 0));
    }

    #[test]
    fn few_blocks_wait_for_the_timeout() {
        assert!(!caught_up(5000, &[(0, 0), (2000, 500)], 500));
        assert!(caught_up(1000, &[(0, 0), (2000, 500)], 2000));
    }

    #[test]
    fn slower_than_the_chain_is_caught_up() {
        let blocks = [(0, 0), (2000, 500), (4000, 1000), (6000, 2000)];
        assert!(caught_up(10_000, &blocks, 3500));
    }

    #[test]
    fn delivery_that_slows_down_is_caught_up() {
        let mut blocks = vec![(0, 0), (2000, 100), (4000, 200), (6000, 300)];
        assert!(!caught_up(5000, &blocks, 500));
        blocks.push((10_000, 3000));
        assert!(caught_up(5000, &blocks, 5000));
    }

    #[test]
    fn far_behind_waits_longer() {
        // An hour behind a chain with 1 s blocks: 36 s, not the 30 s timeout.
        let hour = -3_600_000;
        let blocks: Vec<_> =
            (0..5).map(|n| (hour + i128::from(n) * 1000, n)).collect();
        assert!(!caught_up(30_000, &blocks, 32_000));
        assert!(caught_up(30_000, &blocks, 37_000));
    }
}
