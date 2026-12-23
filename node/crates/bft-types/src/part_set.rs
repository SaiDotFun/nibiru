use std::sync::Arc;

use bytes::{Bytes, BytesMut};
use nibiru_bft_proto::types as pb;

use crate::error::{ensure, validate_hash, Error, Result};
use crate::merkle::{self, Proof};
use crate::{BitArray, Hash, BLOCK_PART_SIZE, MAX_BLOCK_PARTS};

/// The default value is the header of a nil block.
#[derive(
    Clone, Debug, Default, PartialEq, Eq, PartialOrd, Ord, std::hash::Hash,
)]
pub struct PartSetHeader {
    pub total: u32,
    pub hash: Hash,
}

impl PartSetHeader {
    pub fn is_zero(&self) -> bool {
        self.total == 0 && self.hash.is_empty()
    }
}

impl TryFrom<Option<pb::PartSetHeader>> for PartSetHeader {
    type Error = Error;
    fn try_from(h: Option<pb::PartSetHeader>) -> Result<Self> {
        let h = h.unwrap_or_default();
        validate_hash(&h.hash, "PartSetHeader hash")?;
        Ok(Self {
            total: h.total,
            hash: h.hash,
        })
    }
}

impl From<&PartSetHeader> for pb::PartSetHeader {
    fn from(h: &PartSetHeader) -> Self {
        Self {
            total: h.total,
            hash: h.hash.clone(),
        }
    }
}

/// One chunk of an encoded block, as gossiped to peers.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Part {
    pub index: u32,
    pub bytes: Bytes,
    pub proof: Proof,
}

impl Part {
    pub fn validate(&self) -> Result<()> {
        let (index, len) = (i64::from(self.index), self.bytes.len());
        ensure!(len <= BLOCK_PART_SIZE as usize, "part has {len} bytes");
        ensure!(
            index >= self.proof.total.saturating_sub(1)
                || len == BLOCK_PART_SIZE as usize,
            "part {index} is not the last and has {len} bytes"
        );
        ensure!(
            index == self.proof.index,
            "part index {index} but proof index {}",
            self.proof.index
        );
        self.proof.validate()
    }
}

impl TryFrom<pb::Part> for Part {
    type Error = Error;
    fn try_from(p: pb::Part) -> Result<Self> {
        let part = Self {
            index: p.index,
            bytes: p.bytes,
            proof: p.proof.unwrap_or_default().try_into()?,
        };
        part.validate()?;
        Ok(part)
    }
}

impl From<&Part> for pb::Part {
    fn from(p: &Part) -> Self {
        Self {
            index: p.index,
            bytes: p.bytes.clone(),
            proof: Some((&p.proof).into()),
        }
    }
}

/// The parts of one block, complete or still arriving.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PartSet {
    header: PartSetHeader,
    parts: Vec<Option<Arc<Part>>>,
    count: u32,
    byte_size: usize,
}

impl PartSet {
    /// Splits `data` into parts. `part_size` must not be zero.
    pub fn from_data(data: Bytes, part_size: u32) -> Self {
        let size = part_size as usize;
        let chunks: Vec<Bytes> = (0..data.len())
            .step_by(size)
            .map(|start| data.slice(start..data.len().min(start + size)))
            .collect();
        let (root, proofs) = merkle::proofs(&chunks);
        let total = chunks.len() as u32;
        let parts = chunks
            .into_iter()
            .zip(proofs)
            .zip(0..)
            .map(|((bytes, proof), index)| {
                Some(Arc::new(Part {
                    index,
                    bytes,
                    proof,
                }))
            })
            .collect();
        Self {
            header: PartSetHeader {
                total,
                hash: Bytes::copy_from_slice(&root),
            },
            parts,
            count: total,
            byte_size: data.len(),
        }
    }

    /// An empty set to fill with parts from peers. Rejects a header with more
    /// parts than any valid block, because it sizes the allocation.
    pub fn from_header(header: PartSetHeader) -> Result<Self> {
        ensure!(
            header.total <= MAX_BLOCK_PARTS,
            "block has {} parts",
            header.total
        );
        Ok(Self {
            parts: vec![None; header.total as usize],
            header,
            count: 0,
            byte_size: 0,
        })
    }

    pub fn header(&self) -> &PartSetHeader {
        &self.header
    }

    pub fn count(&self) -> u32 {
        self.count
    }

    pub fn byte_size(&self) -> usize {
        self.byte_size
    }

    pub fn is_complete(&self) -> bool {
        self.count == self.header.total
    }

    pub fn part(&self, index: u32) -> Option<&Arc<Part>> {
        self.parts.get(index as usize)?.as_ref()
    }

    pub fn bit_array(&self) -> BitArray {
        BitArray::from_fn(self.parts.len(), |i| self.parts[i].is_some())
    }

    /// Checks the part's proof and stores it. Returns false for a duplicate.
    /// The part must have passed [`Part::validate`].
    pub fn add(&mut self, part: Part) -> Result<bool> {
        ensure!(
            part.index < self.header.total,
            "unexpected part index {}",
            part.index
        );
        let slot = &mut self.parts[part.index as usize];
        if slot.is_some() {
            return Ok(false);
        }
        ensure!(
            part.proof.total == i64::from(self.header.total),
            "proof is for {} parts, not {}",
            part.proof.total,
            self.header.total
        );
        part.proof.verify(&self.header.hash, &part.bytes)?;
        self.count += 1;
        self.byte_size += part.bytes.len();
        *slot = Some(Arc::new(part));
        Ok(true)
    }

    /// The encoded block, or `None` while parts are missing.
    pub fn assemble(&self) -> Option<Bytes> {
        let mut data = BytesMut::with_capacity(self.byte_size);
        for part in &self.parts {
            data.extend_from_slice(&part.as_ref()?.bytes);
        }
        Some(data.freeze())
    }
}
