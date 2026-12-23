//! RFC 6962 Merkle trees over SHA-256, as in `bft/crypto/merkle`.

use bytes::Bytes;
use nibiru_bft_proto::crypto as pb;
use sha2::{Digest, Sha256};

use crate::error::{ensure, Error, Result};

/// Limits a proof from a peer to a tree of 2^100 leaves.
pub const MAX_AUNTS: usize = 100;

pub fn sha256(data: &[u8]) -> [u8; 32] {
    Sha256::digest(data).into()
}

fn leaf_hash(leaf: &[u8]) -> [u8; 32] {
    Sha256::new()
        .chain_update([0])
        .chain_update(leaf)
        .finalize()
        .into()
}

fn inner_hash(left: &[u8], right: &[u8]) -> [u8; 32] {
    Sha256::new()
        .chain_update([1])
        .chain_update(left)
        .chain_update(right)
        .finalize()
        .into()
}

/// The largest power of two below `len`, which must be at least 2.
fn split_point(len: u64) -> u64 {
    1 << (len - 1).ilog2()
}

pub fn root<T: AsRef<[u8]>>(items: &[T]) -> [u8; 32] {
    match items {
        [] => sha256(&[]),
        [item] => leaf_hash(item.as_ref()),
        _ => {
            let (left, right) =
                items.split_at(split_point(items.len() as u64) as usize);
            inner_hash(&root(left), &root(right))
        }
    }
}

/// The root, and a proof for each item.
pub fn proofs<T: AsRef<[u8]>>(items: &[T]) -> ([u8; 32], Vec<Proof>) {
    let mut proofs: Vec<Proof> = items
        .iter()
        .enumerate()
        .map(|(i, item)| Proof {
            total: items.len() as i64,
            index: i as i64,
            leaf_hash: Bytes::copy_from_slice(&leaf_hash(item.as_ref())),
            aunts: Vec::new(),
        })
        .collect();
    let root = fill_aunts(&mut proofs);
    (root, proofs)
}

fn fill_aunts(proofs: &mut [Proof]) -> [u8; 32] {
    match proofs {
        [] => sha256(&[]),
        [proof] => std::array::from_fn(|i| proof.leaf_hash[i]),
        _ => {
            let (left, right) =
                proofs.split_at_mut(split_point(proofs.len() as u64) as usize);
            let (l, r) = (fill_aunts(left), fill_aunts(right));
            for (side, aunt) in [(left, r), (right, l)] {
                let aunt = Bytes::copy_from_slice(&aunt);
                side.iter_mut().for_each(|p| p.aunts.push(aunt.clone()));
            }
            inner_hash(&l, &r)
        }
    }
}

/// Proves that an item is in a tree. `aunts` run from the leaf to the root.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Proof {
    pub total: i64,
    pub index: i64,
    pub leaf_hash: Bytes,
    pub aunts: Vec<Bytes>,
}

impl Proof {
    /// The caller checks `index` and `total` if their values matter.
    pub fn verify(&self, root: &[u8], leaf: &[u8]) -> Result<()> {
        ensure!(self.leaf_hash == leaf_hash(leaf)[..], "invalid leaf hash");
        ensure!(self.root()? == root, "invalid root hash");
        Ok(())
    }

    /// The root this proof leads to.
    pub fn root(&self) -> Result<Bytes> {
        ensure!(
            0 <= self.index && self.index < self.total,
            "invalid index {} of {}",
            self.index,
            self.total
        );
        // Walk down from the root to learn on which side each aunt is.
        let (mut index, mut total) = (self.index as u64, self.total as u64);
        let mut aunts_on_right = Vec::new();
        while total > 1 {
            let left = split_point(total);
            aunts_on_right.push(index < left);
            if index < left {
                total = left;
            } else {
                index -= left;
                total -= left;
            }
        }
        ensure!(
            aunts_on_right.len() == self.aunts.len(),
            "expected {} aunts, got {}",
            aunts_on_right.len(),
            self.aunts.len()
        );
        let mut hash = self.leaf_hash.clone();
        for (aunt, on_right) in
            self.aunts.iter().zip(aunts_on_right.into_iter().rev())
        {
            let (left, right) = if on_right {
                (&hash, aunt)
            } else {
                (aunt, &hash)
            };
            hash = Bytes::copy_from_slice(&inner_hash(left, right));
        }
        Ok(hash)
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(self.total >= 0, "negative proof total");
        ensure!(self.index >= 0, "negative proof index");
        ensure!(
            self.leaf_hash.len() == 32,
            "leaf hash has {} bytes",
            self.leaf_hash.len()
        );
        ensure!(
            self.aunts.len() <= MAX_AUNTS,
            "proof has {} aunts",
            self.aunts.len()
        );
        ensure!(
            self.aunts.iter().all(|a| a.len() == 32),
            "aunt is not 32 bytes"
        );
        Ok(())
    }
}

impl TryFrom<pb::Proof> for Proof {
    type Error = Error;
    fn try_from(p: pb::Proof) -> Result<Self> {
        let proof = Self {
            total: p.total,
            index: p.index,
            leaf_hash: p.leaf_hash,
            aunts: p.aunts,
        };
        proof.validate()?;
        Ok(proof)
    }
}

impl From<&Proof> for pb::Proof {
    fn from(p: &Proof) -> Self {
        Self {
            total: p.total,
            index: p.index,
            leaf_hash: p.leaf_hash.clone(),
            aunts: p.aunts.clone(),
        }
    }
}
