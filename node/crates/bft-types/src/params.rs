use bytes::Bytes;
use nibiru_bft_proto::{types as pb, Duration, Message};

use crate::error::{ensure, required, Error, Result};
use crate::{merkle, Hash, MAX_BLOCK_SIZE};

const NANOS_PER_SECOND: i64 = 1_000_000_000;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ConsensusParams {
    pub block: BlockParams,
    pub evidence: EvidenceParams,
    /// Key types that validators may use. Nibiru allows only `ed25519`.
    pub pub_key_types: Vec<String>,
    pub app_version: u64,
    /// First height with vote extensions, or 0 for never.
    pub vote_extensions_enable_height: i64,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct BlockParams {
    /// -1 allows [`MAX_BLOCK_SIZE`].
    pub max_bytes: i64,
    /// -1 is no limit.
    pub max_gas: i64,
}

/// Evidence is too old once it is past both ages.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct EvidenceParams {
    pub max_age_num_blocks: i64,
    pub max_age_nanos: i64,
    pub max_bytes: i64,
}

impl Default for ConsensusParams {
    fn default() -> Self {
        Self {
            block: BlockParams {
                max_bytes: 22_020_096,
                max_gas: -1,
            },
            evidence: EvidenceParams {
                max_age_num_blocks: 100_000,
                max_age_nanos: 48 * 3600 * NANOS_PER_SECOND,
                max_bytes: 1_048_576,
            },
            pub_key_types: vec!["ed25519".into()],
            app_version: 0,
            vote_extensions_enable_height: 0,
        }
    }
}

impl ConsensusParams {
    /// `ConsensusHash` of a block. Covers only the block limits.
    pub fn hash(&self) -> Hash {
        let params = pb::HashedParams {
            block_max_bytes: self.block.max_bytes,
            block_max_gas: self.block.max_gas,
        };
        Bytes::copy_from_slice(&merkle::sha256(&params.encode_to_vec()))
    }

    pub fn vote_extensions_enabled(&self, height: i64) -> bool {
        let start = self.vote_extensions_enable_height;
        start != 0 && start <= height
    }

    pub fn validate(&self) -> Result<()> {
        let BlockParams { max_bytes, max_gas } = self.block;
        ensure!(
            max_bytes == -1 || (1..=MAX_BLOCK_SIZE).contains(&max_bytes),
            "block.max_bytes {max_bytes} is out of range"
        );
        ensure!(max_gas >= -1, "block.max_gas {max_gas} is below -1");
        let evidence = &self.evidence;
        ensure!(
            evidence.max_age_num_blocks > 0,
            "evidence.max_age_num_blocks is not positive"
        );
        ensure!(
            evidence.max_age_nanos > 0,
            "evidence.max_age_duration is not positive"
        );
        let limit = if max_bytes == -1 {
            MAX_BLOCK_SIZE
        } else {
            max_bytes
        };
        ensure!(
            (0..=limit).contains(&evidence.max_bytes),
            "evidence.max_bytes {} is out of range",
            evidence.max_bytes
        );
        ensure!(
            self.vote_extensions_enable_height >= 0,
            "abci.vote_extensions_enable_height is negative"
        );
        ensure!(
            !self.pub_key_types.is_empty(),
            "validator.pub_key_types is empty"
        );
        for kind in &self.pub_key_types {
            ensure!(
                kind == "ed25519",
                "validator key type {kind} is not supported"
            );
        }
        Ok(())
    }

    /// Checks an update that the application returned at `height`. Vote
    /// extensions can only start later, and cannot change once they started.
    pub fn validate_update(
        &self,
        update: &pb::ConsensusParams,
        height: i64,
    ) -> Result<()> {
        let Some(abci) = &update.abci else {
            return Ok(());
        };
        let (old, new) = (
            self.vote_extensions_enable_height,
            abci.vote_extensions_enable_height,
        );
        ensure!(new >= 0, "vote extensions height is negative");
        if old == new || (old <= 0 && new == 0) {
            return Ok(());
        }
        ensure!(
            old <= 0 || old > height,
            "vote extensions started at height {old}"
        );
        ensure!(
            new == 0 || new > height,
            "vote extensions cannot start in the past"
        );
        Ok(())
    }

    /// These params with the groups that are present in `update`.
    pub fn updated(&self, update: &pb::ConsensusParams) -> Result<Self> {
        let mut params = self.clone();
        if let Some(block) = &update.block {
            params.block = BlockParams {
                max_bytes: block.max_bytes,
                max_gas: block.max_gas,
            };
        }
        if let Some(evidence) = &update.evidence {
            params.evidence = EvidenceParams {
                max_age_num_blocks: evidence.max_age_num_blocks,
                max_age_nanos: nanos(evidence.max_age_duration.as_ref())?,
                max_bytes: evidence.max_bytes,
            };
        }
        if let Some(validator) = &update.validator {
            params.pub_key_types = validator.pub_key_types.clone();
        }
        if let Some(version) = &update.version {
            params.app_version = version.app;
        }
        if let Some(abci) = &update.abci {
            params.vote_extensions_enable_height =
                abci.vote_extensions_enable_height;
        }
        Ok(params)
    }
}

fn nanos(d: Option<&Duration>) -> Result<i64> {
    let Some(d) = d else { return Ok(0) };
    let same_sign =
        d.seconds == 0 || d.nanos == 0 || (d.seconds < 0) == (d.nanos < 0);
    ensure!(
        same_sign && d.nanos.abs_diff(0) < 1_000_000_000,
        "invalid duration"
    );
    d.seconds
        .checked_mul(NANOS_PER_SECOND)
        .and_then(|n| n.checked_add(d.nanos.into()))
        .ok_or_else(|| Error::Invalid("duration is out of range".into()))
}

impl TryFrom<pb::ConsensusParams> for ConsensusParams {
    type Error = Error;
    /// Only the ABCI group may be missing. Does not call `validate`.
    fn try_from(p: pb::ConsensusParams) -> Result<Self> {
        required(p.block.as_ref(), "block params")?;
        required(p.evidence.as_ref(), "evidence params")?;
        required(p.validator.as_ref(), "validator params")?;
        required(p.version.as_ref(), "version params")?;
        Self::default().updated(&p)
    }
}

impl From<&ConsensusParams> for pb::ConsensusParams {
    fn from(p: &ConsensusParams) -> Self {
        Self {
            block: Some(pb::BlockParams {
                max_bytes: p.block.max_bytes,
                max_gas: p.block.max_gas,
            }),
            evidence: Some(pb::EvidenceParams {
                max_age_num_blocks: p.evidence.max_age_num_blocks,
                max_age_duration: Some(Duration {
                    seconds: p.evidence.max_age_nanos / NANOS_PER_SECOND,
                    nanos: (p.evidence.max_age_nanos % NANOS_PER_SECOND) as i32,
                }),
                max_bytes: p.evidence.max_bytes,
            }),
            validator: Some(pb::ValidatorParams {
                pub_key_types: p.pub_key_types.clone(),
            }),
            version: Some(pb::VersionParams { app: p.app_version }),
            abci: Some(pb::AbciParams {
                vote_extensions_enable_height: p.vote_extensions_enable_height,
            }),
        }
    }
}
