//! Token buckets for the rate limits of the rules.

use std::collections::HashMap;
use std::net::IpAddr;
use std::sync::Mutex;
use std::time::{Duration, Instant};

const MAX_BUCKETS: usize = 100_000;
const IDLE: Duration = Duration::from_secs(600);

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum Client {
    /// One bucket for everybody.
    All,
    Ip(IpAddr),
}

struct Bucket {
    tokens: f64,
    at: Instant,
}

/// The limit of one rule. A bucket starts full.
pub struct Limiter {
    per_second: f64,
    burst: f64,
    buckets: Mutex<HashMap<Client, Bucket>>,
}

impl Limiter {
    pub fn new(per_second: f64, burst: u32) -> Self {
        let burst = match burst {
            0 => per_second.floor().max(1.0),
            n => f64::from(n),
        };
        Self {
            per_second,
            burst,
            buckets: Mutex::default(),
        }
    }

    /// Takes one token, or tells how long until there is one.
    pub fn take(&self, client: Client, now: Instant) -> Result<(), Duration> {
        let mut buckets = self.buckets.lock().unwrap();
        if buckets.len() >= MAX_BUCKETS && !buckets.contains_key(&client) {
            self.make_room(&mut buckets, now);
        }
        let bucket = buckets.entry(client).or_insert(Bucket {
            tokens: self.burst,
            at: now,
        });
        let waited = now.saturating_duration_since(bucket.at).as_secs_f64();
        bucket.tokens =
            (bucket.tokens + waited * self.per_second).min(self.burst);
        bucket.at = now;
        if bucket.tokens >= 1.0 {
            bucket.tokens -= 1.0;
            return Ok(());
        }
        let wait = (1.0 - bucket.tokens) / self.per_second;
        Err(Duration::try_from_secs_f64(wait).unwrap_or(Duration::MAX))
    }

    /// Drops the buckets that say nothing anymore, or the older half when a
    /// flood of clients keeps all of them busy.
    fn make_room(&self, buckets: &mut HashMap<Client, Bucket>, now: Instant) {
        let full_after =
            Duration::try_from_secs_f64(self.burst / self.per_second)
                .unwrap_or(IDLE)
                .min(IDLE);
        buckets.retain(|_, b| now.saturating_duration_since(b.at) < full_after);
        if buckets.len() >= MAX_BUCKETS {
            let mut ages: Vec<Instant> =
                buckets.values().map(|b| b.at).collect();
            let middle = ages.len() / 2;
            let middle = *ages.select_nth_unstable(middle).1;
            buckets.retain(|_, b| b.at > middle);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_bucket_empties_and_refills() {
        let limit = Limiter::new(2.0, 3);
        let start = Instant::now();
        for _ in 0..3 {
            limit.take(Client::All, start).unwrap();
        }
        assert_eq!(
            limit.take(Client::All, start),
            Err(Duration::from_millis(500))
        );
        let ip = Client::Ip([10, 0, 0, 1].into());
        limit.take(ip, start).unwrap();
        let later = start + Duration::from_millis(500);
        limit.take(Client::All, later).unwrap();
        limit.take(Client::All, later).unwrap_err();
    }

    #[test]
    fn a_flood_of_clients_stays_bounded() {
        let limit = Limiter::new(1.0, 1);
        let start = Instant::now();
        for i in 0..250_000u32 {
            let ip = Client::Ip(IpAddr::V4(i.into()));
            let _ = limit.take(ip, start + Duration::from_nanos(i.into()));
        }
        assert!(limit.buckets.lock().unwrap().len() <= MAX_BUCKETS);
    }
}
