use nibiru_bft_proto::libs::bits as pb;

use crate::error::{ensure, Error, Result};

/// A fixed-size set of indices. Go's nil array has size 0 here.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct BitArray {
    size: usize,
    words: Vec<u64>,
}

impl BitArray {
    pub fn new(size: usize) -> Self {
        Self {
            size,
            words: vec![0; size.div_ceil(64)],
        }
    }

    pub fn from_fn(size: usize, f: impl Fn(usize) -> bool) -> Self {
        let mut bits = Self::new(size);
        for i in (0..size).filter(|&i| f(i)) {
            bits.words[i / 64] |= 1 << (i % 64);
        }
        bits
    }

    pub fn size(&self) -> usize {
        self.size
    }

    pub fn get(&self, i: usize) -> bool {
        i < self.size && self.words[i / 64] >> (i % 64) & 1 == 1
    }

    /// Returns false if `i` is out of range.
    pub fn set(&mut self, i: usize, value: bool) -> bool {
        if i >= self.size {
            return false;
        }
        let bit = 1 << (i % 64);
        if value {
            self.words[i / 64] |= bit;
        } else {
            self.words[i / 64] &= !bit;
        }
        true
    }

    /// The set indices, in order. Gossip picks a random one of these.
    pub fn ones(&self) -> impl Iterator<Item = usize> + '_ {
        (0..self.size).filter(|&i| self.get(i))
    }

    pub fn is_empty(&self) -> bool {
        self.ones().next().is_none()
    }

    pub fn is_full(&self) -> bool {
        (0..self.size).all(|i| self.get(i))
    }

    /// Has the size of the larger operand.
    pub fn or(&self, other: &Self) -> Self {
        Self::from_fn(self.size.max(other.size), |i| self.get(i) || other.get(i))
    }

    /// Has the size of the smaller operand.
    pub fn and(&self, other: &Self) -> Self {
        Self::from_fn(self.size.min(other.size), |i| self.get(i) && other.get(i))
    }

    pub fn not(&self) -> Self {
        Self::from_fn(self.size, |i| !self.get(i))
    }

    /// The indices in `self` that `other` does not have.
    pub fn sub(&self, other: &Self) -> Self {
        Self::from_fn(self.size, |i| self.get(i) && !other.get(i))
    }
}

impl TryFrom<pb::BitArray> for BitArray {
    type Error = Error;
    fn try_from(bits: pb::BitArray) -> Result<Self> {
        let words = bits.elems.len();
        let size = usize::try_from(bits.bits).unwrap_or(usize::MAX);
        ensure!(
            size.div_ceil(64) == words,
            "bit array of {} bits has {words} words",
            bits.bits
        );
        Ok(Self {
            size,
            words: bits.elems,
        })
    }
}

/// `None` for an empty array.
impl From<&BitArray> for Option<pb::BitArray> {
    fn from(bits: &BitArray) -> Self {
        (bits.size > 0).then(|| pb::BitArray {
            bits: bits.size as i64,
            elems: bits.words.clone(),
        })
    }
}
