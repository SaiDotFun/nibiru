//! Limits how often something is logged.

use std::sync::Mutex;
use std::time::{Duration, Instant};

/// Allows one log line per second, so that many requests cannot fill the log.
#[derive(Default)]
pub(crate) struct OncePerSecond(Mutex<Option<Instant>>);

impl OncePerSecond {
    /// Whether a line may be written now. If so, the next second starts.
    pub fn allows(&self) -> bool {
        let mut last = self.0.lock().unwrap_or_else(|e| e.into_inner());
        if last.is_some_and(|at| at.elapsed() < Duration::from_secs(1)) {
            return false;
        }
        *last = Some(Instant::now());
        true
    }

    #[cfg(test)]
    pub fn reset(&self) {
        *self.0.lock().unwrap() = None;
    }
}

#[test]
fn allows_one_line_per_second() {
    let limit = OncePerSecond::default();
    assert!(limit.allows());
    assert!(!limit.allows());
    std::thread::sleep(Duration::from_millis(1100));
    assert!(limit.allows());
}
