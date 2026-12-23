//! Which heights are indexed, and whether neighboring blocks link.

use nibiru_search_types::{BlockRecord, Error};

use crate::wire::{DecodeError, Reader, Writer};

const VERSION: u8 = 1;

/// What coverage needs to know about one block.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Link {
    pub height: u64,
    pub hash: [u8; 32],
    pub parent_hash: [u8; 32],
}

impl From<&BlockRecord> for Link {
    fn from(b: &BlockRecord) -> Self {
        Self {
            height: b.height,
            hash: b.hash,
            parent_hash: b.parent_hash,
        }
    }
}

/// Indexed heights `from..=to`. Every block in it links to the one before.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Range {
    pub from: u64,
    pub to: u64,
    /// Parent hash of the block at `from`.
    pub parent_hash: [u8; 32],
    /// Hash of the block at `to`.
    pub hash: [u8; 32],
}

/// Indexed ranges, ascending and with at least one missing height between
/// neighbors.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Coverage(Vec<Range>);

impl Coverage {
    pub fn ranges(&self) -> &[Range] {
        &self.0
    }

    /// The form `SearchStore::coverage` returns.
    pub fn heights(&self) -> Vec<(u64, u64)> {
        self.0.iter().map(|r| (r.from, r.to)).collect()
    }

    /// Adds one block and joins the ranges it connects. Returns `false` when
    /// the height is already covered, in which case the caller has nothing to
    /// write.
    ///
    /// `stored_hash` reads the hash of a covered height from the caller's
    /// store. A different hash there, or a neighbor that does not link, gives
    /// `Error::Conflict` with the height of `block`, and nothing changes.
    pub fn insert(
        &mut self,
        block: Link,
        stored_hash: impl FnOnce(u64) -> Result<[u8; 32], Error>,
    ) -> Result<bool, Error> {
        let Link {
            height,
            hash,
            parent_hash,
        } = block;
        // The first range that ends at or above the block.
        let i = self.0.partition_point(|r| r.to < height);
        if self.0.get(i).is_some_and(|r| r.from <= height) {
            return if stored_hash(height)? == hash {
                Ok(false)
            } else {
                Err(Error::Conflict(height))
            };
        }
        let left = i > 0 && self.0[i - 1].to + 1 == height;
        let right = self.0.get(i).is_some_and(|r| r.from - 1 == height);
        if (left && self.0[i - 1].hash != parent_hash)
            || (right && self.0[i].parent_hash != hash)
        {
            return Err(Error::Conflict(height));
        }
        match (left, right) {
            (true, true) => {
                let next = self.0.remove(i);
                self.0[i - 1].to = next.to;
                self.0[i - 1].hash = next.hash;
            }
            (true, false) => {
                self.0[i - 1].to = height;
                self.0[i - 1].hash = hash;
            }
            (false, true) => {
                self.0[i].from = height;
                self.0[i].parent_hash = parent_hash;
            }
            (false, false) => {
                self.0.insert(
                    i,
                    Range {
                        from: height,
                        to: height,
                        parent_hash,
                        hash,
                    },
                );
            }
        }
        Ok(true)
    }

    pub fn encode(&self) -> Vec<u8> {
        let mut w = Writer::new(VERSION);
        w.uint(self.0.len() as u64);
        for r in &self.0 {
            w.uint(r.from);
            w.uint(r.to);
            w.out.extend_from_slice(&r.parent_hash);
            w.out.extend_from_slice(&r.hash);
        }
        w.out
    }

    pub fn decode(bytes: &[u8]) -> Result<Self, DecodeError> {
        let mut r = Reader::new(bytes, VERSION)?;
        let mut ranges: Vec<Range> = Vec::new();
        for _ in 0..r.uint()? {
            let range = Range {
                from: r.uint()?,
                to: r.uint()?,
                parent_hash: r.array()?,
                hash: r.array()?,
            };
            let apart = ranges.last().is_none_or(|p| {
                range.from.checked_sub(p.to).is_some_and(|d| d > 1)
            });
            if range.from > range.to || !apart {
                return Err(DecodeError::Coverage);
            }
            ranges.push(range);
        }
        r.finish()?;
        Ok(Self(ranges))
    }
}

/// Heights in `from..=to` that `covered` lacks, ascending. `covered` is what
/// `SearchStore::coverage` returns.
pub fn gaps(
    covered: &[(u64, u64)],
    from: u64,
    to: u64,
) -> impl DoubleEndedIterator<Item = (u64, u64)> + '_ {
    // A gap lies before each range and after the last one.
    (0..=covered.len()).filter_map(move |i| {
        let start = match i.checked_sub(1) {
            None => from,
            Some(p) => from.max(covered[p].1.checked_add(1)?),
        };
        let end = match covered.get(i) {
            None => to,
            Some(r) => to.min(r.0.checked_sub(1)?),
        };
        (start <= end).then_some((start, end))
    })
}

/// Fails with the first missing part of `from..=to`. Call it before answering
/// a query over those heights.
pub fn require(covered: &[(u64, u64)], from: u64, to: u64) -> Result<(), Error> {
    match gaps(covered, from, to).next() {
        None => Ok(()),
        Some((from, to)) => Err(Error::NotCovered { from, to }),
    }
}

#[cfg(test)]
#[path = "coverage_test.rs"]
mod tests;
