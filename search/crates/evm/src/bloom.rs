//! The 2048-bit Ethereum log bloom filter.

use crate::block::Log;
use crate::tx::keccak;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Bloom(pub [u8; 256]);

impl Default for Bloom {
    fn default() -> Self {
        Self([0; 256])
    }
}

/// Byte and mask of the three bits that `item` sets.
fn bits(item: &[u8]) -> [(usize, u8); 3] {
    let h = keccak(item);
    [0, 2, 4].map(|i| {
        let bit = usize::from(u16::from_be_bytes([h[i], h[i + 1]]) & 0x7ff);
        (255 - bit / 8, 1 << (bit % 8))
    })
}

impl Bloom {
    pub fn of(logs: &[Log]) -> Self {
        let mut bloom = Self::default();
        for log in logs {
            bloom.add(&log.address);
            log.topics.iter().for_each(|t| bloom.add(t));
        }
        bloom
    }

    fn add(&mut self, item: &[u8]) {
        for (byte, mask) in bits(item) {
            self.0[byte] |= mask;
        }
    }

    pub fn may_contain(&self, item: &[u8]) -> bool {
        bits(item)
            .iter()
            .all(|(byte, mask)| self.0[*byte] & mask != 0)
    }

    pub fn is_zero(&self) -> bool {
        self.0.iter().all(|b| *b == 0)
    }
}
