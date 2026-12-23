use bytes::Bytes;
use nibiru_bft_proto::{types as pb, Message};

use crate::error::{ensure, Error, Result};
use crate::{
    Address, BlockId, BlockIdFlag, CommitSig, ExtendedCommitSig, PublicKey,
    Time, BLOCK_PART_SIZE, MAX_BLOCK_SIZE,
};

/// The size of an ML-DSA-65 signature. A block reserves this much for each
/// signature.
pub const MAX_SIGNATURE_SIZE: usize = 3309;

pub(crate) fn validate_signature(signature: &[u8]) -> Result<()> {
    ensure!(!signature.is_empty(), "signature is missing");
    ensure!(
        signature.len() <= MAX_SIGNATURE_SIZE,
        "signature has {} bytes",
        signature.len()
    );
    Ok(())
}

#[derive(
    Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, std::hash::Hash,
)]
pub enum VoteType {
    Prevote = 1,
    Precommit = 2,
}

impl TryFrom<i32> for VoteType {
    type Error = Error;
    fn try_from(t: i32) -> Result<Self> {
        match t {
            1 => Ok(Self::Prevote),
            2 => Ok(Self::Precommit),
            _ => Err(Error::Invalid(format!("{t} is not a vote type"))),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Vote {
    pub vote_type: VoteType,
    pub height: i64,
    pub round: i32,
    /// Zero in a vote for nil.
    pub block_id: BlockId,
    pub timestamp: Time,
    pub validator_address: Address,
    pub validator_index: i32,
    pub signature: Bytes,
    pub extension: Bytes,
    pub extension_signature: Bytes,
}

impl Vote {
    /// What the validator signs: a length-prefixed `CanonicalVote`.
    pub fn sign_bytes(&self, chain_id: &str) -> Vec<u8> {
        pb::CanonicalVote {
            r#type: self.vote_type as i32,
            height: self.height,
            round: self.round.into(),
            block_id: self.block_id.canonical(),
            timestamp: Some(self.timestamp.into()),
            chain_id: chain_id.into(),
        }
        .encode_length_delimited_to_vec()
    }

    pub fn extension_sign_bytes(&self, chain_id: &str) -> Vec<u8> {
        pb::CanonicalVoteExtension {
            extension: self.extension.clone(),
            height: self.height,
            round: self.round.into(),
            chain_id: chain_id.into(),
        }
        .encode_length_delimited_to_vec()
    }

    /// Only precommits for a block carry an extension.
    pub fn can_have_extension(&self) -> bool {
        self.vote_type == VoteType::Precommit && !self.block_id.is_zero()
    }

    /// Checks the signer and the vote signature, not the extension's.
    pub fn verify(&self, chain_id: &str, key: &PublicKey) -> Result<()> {
        ensure!(
            self.validator_address == key.address()[..],
            "invalid validator address"
        );
        ensure!(
            key.verify(&self.sign_bytes(chain_id), &self.signature),
            "invalid vote signature"
        );
        Ok(())
    }

    /// Passes a vote that cannot have an extension.
    pub fn verify_extension(
        &self,
        chain_id: &str,
        key: &PublicKey,
    ) -> Result<()> {
        ensure!(
            !self.can_have_extension()
                || key.verify(
                    &self.extension_sign_bytes(chain_id),
                    &self.extension_signature
                ),
            "invalid vote extension signature"
        );
        Ok(())
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(
            self.height > 0,
            "vote height {} is not positive",
            self.height
        );
        ensure!(self.round >= 0, "negative vote round");
        self.block_id.validate()?;
        ensure!(
            self.block_id.is_zero() || self.block_id.is_complete(),
            "vote block ID is neither empty nor complete"
        );
        ensure!(
            self.validator_address.len() == 20,
            "validator address has {} bytes",
            self.validator_address.len()
        );
        ensure!(self.validator_index >= 0, "negative validator index");
        validate_signature(&self.signature)?;
        let (extension, signature) =
            (self.extension.len(), self.extension_signature.len());
        if self.can_have_extension() {
            ensure!(
                signature <= MAX_SIGNATURE_SIZE,
                "extension signature has {signature} bytes"
            );
            ensure!(
                signature > 0 || extension == 0,
                "vote extension is not signed"
            );
        } else {
            ensure!(
                extension == 0 && signature == 0,
                "unexpected vote extension"
            );
        }
        Ok(())
    }

    /// The vote must be valid, so its block ID is empty or complete.
    pub fn commit_sig(&self) -> CommitSig {
        CommitSig {
            flag: if self.block_id.is_zero() {
                BlockIdFlag::Nil
            } else {
                BlockIdFlag::Commit
            },
            validator_address: self.validator_address.clone(),
            timestamp: self.timestamp,
            signature: self.signature.clone(),
        }
    }

    pub fn extended_commit_sig(&self) -> ExtendedCommitSig {
        ExtendedCommitSig {
            sig: self.commit_sig(),
            extension: self.extension.clone(),
            extension_signature: self.extension_signature.clone(),
        }
    }
}

impl TryFrom<pb::Vote> for Vote {
    type Error = Error;
    fn try_from(v: pb::Vote) -> Result<Self> {
        let vote = Self {
            vote_type: v.r#type.try_into()?,
            height: v.height,
            round: v.round,
            block_id: v.block_id.try_into()?,
            timestamp: v.timestamp.try_into()?,
            validator_address: v.validator_address,
            validator_index: v.validator_index,
            signature: v.signature,
            extension: v.extension,
            extension_signature: v.extension_signature,
        };
        vote.validate()?;
        Ok(vote)
    }
}

impl From<&Vote> for pb::Vote {
    fn from(v: &Vote) -> Self {
        Self {
            r#type: v.vote_type as i32,
            height: v.height,
            round: v.round,
            block_id: Some((&v.block_id).into()),
            timestamp: Some(v.timestamp.into()),
            validator_address: v.validator_address.clone(),
            validator_index: v.validator_index,
            signature: v.signature.clone(),
            extension: v.extension.clone(),
            extension_signature: v.extension_signature.clone(),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Proposal {
    pub height: i64,
    pub round: i32,
    /// The round whose +2/3 prevotes allow proposing this block again, or -1.
    pub pol_round: i32,
    pub block_id: BlockId,
    pub timestamp: Time,
    pub signature: Bytes,
}

impl Proposal {
    /// What the proposer signs: a length-prefixed `CanonicalProposal`.
    pub fn sign_bytes(&self, chain_id: &str) -> Vec<u8> {
        pb::CanonicalProposal {
            r#type: pb::SignedMsgType::Proposal as i32,
            height: self.height,
            round: self.round.into(),
            pol_round: self.pol_round.into(),
            block_id: self.block_id.canonical(),
            timestamp: Some(self.timestamp.into()),
            chain_id: chain_id.into(),
        }
        .encode_length_delimited_to_vec()
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(self.height >= 0, "negative proposal height");
        ensure!(self.round >= 0, "negative proposal round");
        ensure!(
            self.pol_round >= -1,
            "proposal POL round {} is below -1",
            self.pol_round
        );
        self.block_id.validate()?;
        ensure!(
            self.block_id.is_complete(),
            "proposal block ID is not complete"
        );
        validate_signature(&self.signature)
    }

    /// Rejects a block with more parts than `max_bytes` can fill. -1 stands
    /// for the largest size any block may have.
    pub fn validate_block_size(&self, max_bytes: i64) -> Result<()> {
        let max_bytes = if max_bytes == -1 {
            MAX_BLOCK_SIZE
        } else {
            max_bytes
        };
        let max_parts = (max_bytes - 1) / i64::from(BLOCK_PART_SIZE) + 1;
        let parts = self.block_id.parts.total;
        ensure!(
            i64::from(parts) <= max_parts,
            "proposal has {parts} parts, max {max_parts}"
        );
        Ok(())
    }
}

impl TryFrom<pb::Proposal> for Proposal {
    type Error = Error;
    fn try_from(p: pb::Proposal) -> Result<Self> {
        ensure!(
            p.r#type == pb::SignedMsgType::Proposal as i32,
            "{} is not the proposal type",
            p.r#type
        );
        let proposal = Self {
            height: p.height,
            round: p.round,
            pol_round: p.pol_round,
            block_id: p.block_id.try_into()?,
            timestamp: p.timestamp.try_into()?,
            signature: p.signature,
        };
        proposal.validate()?;
        Ok(proposal)
    }
}

impl From<&Proposal> for pb::Proposal {
    fn from(p: &Proposal) -> Self {
        Self {
            r#type: pb::SignedMsgType::Proposal as i32,
            height: p.height,
            round: p.round,
            pol_round: p.pol_round,
            block_id: Some((&p.block_id).into()),
            timestamp: Some(p.timestamp.into()),
            signature: p.signature.clone(),
        }
    }
}
