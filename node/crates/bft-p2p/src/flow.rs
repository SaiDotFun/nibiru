//! Byte rates per connection, after `bft/libs/flowrate`.

use std::sync::{Mutex, PoisonError};
use std::time::Duration;

use tokio::time::Instant;

const SAMPLE: Duration = Duration::from_millis(100);
const AVERAGE_WINDOW: f64 = 1.0;

/// Transfer totals and rates in bytes per second.
#[derive(Clone, Copy, Debug, Default, PartialEq)]
pub struct FlowStatus {
    pub duration: Duration,
    /// Time since the last byte.
    pub idle: Duration,
    pub bytes: u64,
    pub samples: u64,
    pub instant_rate: f64,
    pub current_rate: f64,
    pub average_rate: f64,
    pub peak_rate: f64,
}

pub(crate) struct Monitor(Mutex<State>);

struct State {
    start: Instant,
    last_byte: Instant,
    sample_start: Instant,
    sample_bytes: u64,
    /// Totals of the finished samples.
    total: FlowStatus,
}

impl State {
    /// Closes the current sample if its time is over.
    fn roll(&mut self, now: Instant) {
        let elapsed = now - self.sample_start;
        if elapsed < SAMPLE {
            return;
        }
        let secs = elapsed.as_secs_f64();
        let rate = self.sample_bytes as f64 / secs;
        let t = &mut self.total;
        t.current_rate = match t.samples {
            0 => rate,
            _ => rate + (-secs / AVERAGE_WINDOW).exp() * (t.current_rate - rate),
        };
        t.instant_rate = rate;
        t.peak_rate = t.peak_rate.max(rate);
        t.bytes += self.sample_bytes;
        t.samples += 1;
        self.sample_bytes = 0;
        self.sample_start = now;
    }
}

impl Monitor {
    pub fn new() -> Self {
        let now = Instant::now();
        Self(Mutex::new(State {
            start: now,
            last_byte: now,
            sample_start: now,
            sample_bytes: 0,
            total: FlowStatus::default(),
        }))
    }

    fn state(&self) -> std::sync::MutexGuard<'_, State> {
        self.0.lock().unwrap_or_else(PoisonError::into_inner)
    }

    pub fn add(&self, bytes: usize) {
        let mut s = self.state();
        let now = Instant::now();
        s.sample_bytes += bytes as u64;
        s.last_byte = now;
        s.roll(now);
    }

    /// Waits until this sample has moved less than its share of `rate` bytes
    /// per second. Zero means no limit.
    pub async fn wait(&self, rate: u64) {
        let share = (rate / 10).max(1);
        while rate > 0 {
            let next = {
                let mut s = self.state();
                s.roll(Instant::now());
                if s.sample_bytes < share {
                    return;
                }
                s.sample_start + SAMPLE
            };
            tokio::time::sleep_until(next).await;
        }
    }

    pub fn status(&self) -> FlowStatus {
        let mut s = self.state();
        let now = Instant::now();
        s.roll(now);
        let mut status = s.total;
        status.bytes += s.sample_bytes;
        status.duration = now - s.start;
        status.idle = now - s.last_byte;
        if !status.duration.is_zero() {
            status.average_rate =
                status.bytes as f64 / status.duration.as_secs_f64();
        }
        status
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test(start_paused = true)]
    async fn limits_to_the_rate() {
        let m = Monitor::new();
        let start = Instant::now();
        for _ in 0..100 {
            m.wait(10_000).await;
            m.add(1_000);
        }
        // Each 100 ms sample has room for one write of 1,000 bytes.
        let took = start.elapsed().as_secs_f64();
        assert!((9.8..10.2).contains(&took), "{took}");
        let s = m.status();
        assert_eq!(s.bytes, 100_000);
        assert!((9_000.0..11_000.0).contains(&s.current_rate), "{s:?}");

        let start = Instant::now();
        m.add(1 << 30);
        m.wait(0).await;
        assert!(start.elapsed().is_zero());
    }
}
