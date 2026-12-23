use nibiru_bft_proto::Timestamp;

use crate::error::{ensure, Error, Result};

/// A UTC instant. The default is Go's zero time, January 1 of year 1, which is
/// also what Go reads from a message without a timestamp.
#[derive(
    Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, std::hash::Hash,
)]
pub struct Time {
    seconds: i64,
    nanos: i32,
}

/// Seconds at the start of year 10000, the first that protobuf cannot hold.
const END: i64 = 253_402_300_800;

impl Time {
    pub const ZERO: Self = Self {
        seconds: -62_135_596_800,
        nanos: 0,
    };

    pub fn new(seconds: i64, nanos: i32) -> Result<Self> {
        ensure!(
            (Self::ZERO.seconds..END).contains(&seconds)
                && (0..1_000_000_000).contains(&nanos),
            "timestamp {seconds}s {nanos}ns is out of range"
        );
        Ok(Self { seconds, nanos })
    }

    /// Every `i64` of nanoseconds is in range: the years 1677 to 2262.
    pub fn from_unix_nanos(nanos: i64) -> Self {
        const SECOND: i64 = 1_000_000_000;
        Self {
            seconds: nanos.div_euclid(SECOND),
            nanos: nanos.rem_euclid(SECOND) as i32,
        }
    }

    pub fn unix_nanos(&self) -> i128 {
        i128::from(self.seconds) * 1_000_000_000 + i128::from(self.nanos)
    }

    pub fn seconds(&self) -> i64 {
        self.seconds
    }

    pub fn nanos(&self) -> i32 {
        self.nanos
    }

    pub fn is_zero(&self) -> bool {
        *self == Self::ZERO
    }
}

impl Default for Time {
    fn default() -> Self {
        Self::ZERO
    }
}

impl TryFrom<Option<Timestamp>> for Time {
    type Error = Error;
    fn try_from(t: Option<Timestamp>) -> Result<Self> {
        t.map_or(Ok(Self::ZERO), |t| Self::new(t.seconds, t.nanos))
    }
}

impl From<Time> for Timestamp {
    fn from(t: Time) -> Self {
        Self {
            seconds: t.seconds,
            nanos: t.nanos,
        }
    }
}
