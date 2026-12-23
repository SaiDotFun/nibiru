use bytes::Bytes;
use nibiru_bft_proto::{types as pb, Message};

use crate::error::{ensure, Error, Result};
use crate::vote::validate_signature;
use crate::{
    merkle, Address, BlockId, Hash, Time, Vote, VoteType, MAX_SIGNATURE_SIZE,
};

pub const MAX_VOTE_EXTENSION_SIZE: usize = 1024 * 1024;

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, std::hash::Hash)]
pub enum BlockIdFlag {
    /// No vote arrived from this validator.
    #[default]
    Absent = 1,
    Commit = 2,
    Nil = 3,
}

impl TryFrom<i32> for BlockIdFlag {
    type Error = Error;
    fn try_from(flag: i32) -> Result<Self> {
        // The flag is one byte.
        match flag as u8 {
            1 => Ok(Self::Absent),
            2 => Ok(Self::Commit),
            3 => Ok(Self::Nil),
            _ => Err(Error::Invalid(format!("unknown BlockIDFlag {flag}"))),
        }
    }
}

/// One validator's precommit. The default is an absent one.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct CommitSig {
    pub flag: BlockIdFlag,
    pub validator_address: Address,
    pub timestamp: Time,
    pub signature: Bytes,
}

impl CommitSig {
    pub fn validate(&self) -> Result<()> {
        if self.flag == BlockIdFlag::Absent {
            ensure!(
                *self == Self::default(),
                "absent commit signature has data"
            );
            return Ok(());
        }
        ensure!(
            self.validator_address.len() == 20,
            "validator address has {} bytes",
            self.validator_address.len()
        );
        validate_signature(&self.signature)
    }
}

impl TryFrom<pb::CommitSig> for CommitSig {
    type Error = Error;
    fn try_from(s: pb::CommitSig) -> Result<Self> {
        let sig = Self {
            flag: s.block_id_flag.try_into()?,
            validator_address: s.validator_address,
            timestamp: s.timestamp.try_into()?,
            signature: s.signature,
        };
        sig.validate()?;
        Ok(sig)
    }
}

impl From<&CommitSig> for pb::CommitSig {
    fn from(s: &CommitSig) -> Self {
        Self {
            block_id_flag: s.flag as i32,
            validator_address: s.validator_address.clone(),
            timestamp: Some(s.timestamp.into()),
            signature: s.signature.clone(),
        }
    }
}

/// Precommits for a block, one per validator in validator set order. The
/// default is the last commit of the first block.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Commit {
    pub height: i64,
    pub round: i32,
    pub block_id: BlockId,
    pub signatures: Vec<CommitSig>,
}

impl Commit {
    pub fn hash(&self) -> Hash {
        let leaves: Vec<_> = self
            .signatures
            .iter()
            .map(|s| pb::CommitSig::from(s).encode_to_vec())
            .collect();
        Bytes::copy_from_slice(&merkle::root(&leaves))
    }

    /// The precommit at `index`, or `None` if it is absent.
    pub fn vote(&self, index: usize) -> Option<Vote> {
        vote(
            self.height,
            self.round,
            &self.block_id,
            index,
            self.signatures.get(index)?,
        )
    }

    pub fn validate(&self) -> Result<()> {
        validate_commit(
            self.height,
            self.round,
            &self.block_id,
            self.signatures.len(),
        )?;
        if self.height >= 1 {
            for (i, sig) in self.signatures.iter().enumerate() {
                sig.validate()
                    .map_err(|e| e.within(format!("commit signature {i}")))?;
            }
        }
        Ok(())
    }
}

fn vote(
    height: i64,
    round: i32,
    block_id: &BlockId,
    index: usize,
    sig: &CommitSig,
) -> Option<Vote> {
    Some(Vote {
        vote_type: VoteType::Precommit,
        height,
        round,
        block_id: match sig.flag {
            BlockIdFlag::Absent => return None,
            BlockIdFlag::Commit => block_id.clone(),
            BlockIdFlag::Nil => BlockId::default(),
        },
        timestamp: sig.timestamp,
        validator_address: sig.validator_address.clone(),
        validator_index: index as i32,
        signature: sig.signature.clone(),
        extension: Bytes::new(),
        extension_signature: Bytes::new(),
    })
}

fn validate_commit(
    height: i64,
    round: i32,
    block_id: &BlockId,
    signatures: usize,
) -> Result<()> {
    ensure!(height >= 0, "negative commit height");
    ensure!(round >= 0, "negative commit round");
    ensure!(
        height == 0 || !block_id.is_zero(),
        "commit is for a nil block"
    );
    ensure!(height == 0 || signatures > 0, "commit has no signatures");
    Ok(())
}

impl TryFrom<pb::Commit> for Commit {
    type Error = Error;
    fn try_from(c: pb::Commit) -> Result<Self> {
        let commit = Self {
            height: c.height,
            round: c.round,
            block_id: c.block_id.try_into()?,
            signatures: c
                .signatures
                .into_iter()
                .map(TryInto::try_into)
                .collect::<Result<_>>()?,
        };
        commit.validate()?;
        Ok(commit)
    }
}

impl From<&Commit> for pb::Commit {
    fn from(c: &Commit) -> Self {
        Self {
            height: c.height,
            round: c.round,
            block_id: Some((&c.block_id).into()),
            signatures: c.signatures.iter().map(Into::into).collect(),
        }
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ExtendedCommitSig {
    pub sig: CommitSig,
    pub extension: Bytes,
    pub extension_signature: Bytes,
}

impl ExtendedCommitSig {
    pub fn validate(&self) -> Result<()> {
        self.sig.validate()?;
        let (extension, signature) =
            (self.extension.len(), self.extension_signature.len());
        if self.sig.flag == BlockIdFlag::Commit {
            ensure!(
                extension <= MAX_VOTE_EXTENSION_SIZE,
                "vote extension has {extension} bytes"
            );
            ensure!(
                signature <= MAX_SIGNATURE_SIZE,
                "extension signature has {signature} bytes"
            );
        } else {
            ensure!(
                signature > 0 || extension == 0,
                "vote extension is not signed"
            );
        }
        Ok(())
    }

    /// Checks that extension data is present exactly where it should be.
    pub fn ensure_extension(&self, enabled: bool) -> Result<()> {
        let (extension, signature) =
            (&self.extension, &self.extension_signature);
        if enabled && self.sig.flag == BlockIdFlag::Commit {
            ensure!(
                !signature.is_empty(),
                "vote extension signature is missing"
            );
        } else {
            ensure!(
                extension.is_empty() && signature.is_empty(),
                "unexpected vote extension"
            );
        }
        Ok(())
    }
}

impl TryFrom<pb::ExtendedCommitSig> for ExtendedCommitSig {
    type Error = Error;
    fn try_from(s: pb::ExtendedCommitSig) -> Result<Self> {
        let sig = Self {
            sig: CommitSig {
                flag: s.block_id_flag.try_into()?,
                validator_address: s.validator_address,
                timestamp: s.timestamp.try_into()?,
                signature: s.signature,
            },
            extension: s.extension,
            extension_signature: s.extension_signature,
        };
        sig.validate()?;
        Ok(sig)
    }
}

impl From<&ExtendedCommitSig> for pb::ExtendedCommitSig {
    fn from(s: &ExtendedCommitSig) -> Self {
        Self {
            block_id_flag: s.sig.flag as i32,
            validator_address: s.sig.validator_address.clone(),
            timestamp: Some(s.sig.timestamp.into()),
            signature: s.sig.signature.clone(),
            extension: s.extension.clone(),
            extension_signature: s.extension_signature.clone(),
        }
    }
}

/// A [`Commit`] that also keeps the vote extensions.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ExtendedCommit {
    pub height: i64,
    pub round: i32,
    pub block_id: BlockId,
    pub signatures: Vec<ExtendedCommitSig>,
}

impl ExtendedCommit {
    pub fn to_commit(&self) -> Commit {
        Commit {
            height: self.height,
            round: self.round,
            block_id: self.block_id.clone(),
            signatures: self.signatures.iter().map(|s| s.sig.clone()).collect(),
        }
    }

    /// The precommit at `index`, or `None` if it is absent.
    pub fn vote(&self, index: usize) -> Option<Vote> {
        let s = self.signatures.get(index)?;
        let vote = vote(self.height, self.round, &self.block_id, index, &s.sig)?;
        Some(Vote {
            extension: s.extension.clone(),
            extension_signature: s.extension_signature.clone(),
            ..vote
        })
    }

    pub fn ensure_extensions(&self, enabled: bool) -> Result<()> {
        self.signatures
            .iter()
            .try_for_each(|s| s.ensure_extension(enabled))
    }

    pub fn validate(&self) -> Result<()> {
        validate_commit(
            self.height,
            self.round,
            &self.block_id,
            self.signatures.len(),
        )?;
        if self.height >= 1 {
            for (i, sig) in self.signatures.iter().enumerate() {
                sig.validate()
                    .map_err(|e| e.within(format!("commit signature {i}")))?;
            }
        }
        Ok(())
    }
}

/// Wraps a commit for APIs that take an extended one, without extensions.
impl From<Commit> for ExtendedCommit {
    fn from(c: Commit) -> Self {
        Self {
            height: c.height,
            round: c.round,
            block_id: c.block_id,
            signatures: c
                .signatures
                .into_iter()
                .map(|sig| ExtendedCommitSig {
                    sig,
                    ..Default::default()
                })
                .collect(),
        }
    }
}

impl TryFrom<pb::ExtendedCommit> for ExtendedCommit {
    type Error = Error;
    fn try_from(c: pb::ExtendedCommit) -> Result<Self> {
        let commit = Self {
            height: c.height,
            round: c.round,
            block_id: c.block_id.try_into()?,
            signatures: c
                .extended_signatures
                .into_iter()
                .map(TryInto::try_into)
                .collect::<Result<_>>()?,
        };
        commit.validate()?;
        Ok(commit)
    }
}

impl From<&ExtendedCommit> for pb::ExtendedCommit {
    fn from(c: &ExtendedCommit) -> Self {
        Self {
            height: c.height,
            round: c.round,
            block_id: Some((&c.block_id).into()),
            extended_signatures: c.signatures.iter().map(Into::into).collect(),
        }
    }
}
