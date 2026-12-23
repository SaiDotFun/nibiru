use bytes::Bytes;
use nibiru_bft_proto::types::evidence::Sum;
use nibiru_bft_proto::{abci, types as pb, Message};

use crate::error::{ensure, required, Error, Result};
use crate::{merkle, Commit, Hash, Header, Time, Validator, ValidatorSet, Vote};

/// A header and the commit that proves it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SignedHeader {
    pub header: Header,
    pub commit: Commit,
}

impl SignedHeader {
    /// Checks that the parts agree. Does not verify signatures.
    pub fn validate(&self, chain_id: impl AsRef<[u8]>) -> Result<()> {
        let (header, commit) = (&self.header, &self.commit);
        header.validate()?;
        commit.validate()?;
        ensure!(
            header.chain_id == chain_id.as_ref(),
            "header is for chain {:?}",
            header.chain_id
        );
        ensure!(
            commit.height == header.height,
            "header height {} but commit height {}",
            header.height,
            commit.height
        );
        ensure!(
            commit.block_id.hash == header.hash(),
            "commit is for another header"
        );
        Ok(())
    }
}

impl TryFrom<pb::SignedHeader> for SignedHeader {
    type Error = Error;
    fn try_from(sh: pb::SignedHeader) -> Result<Self> {
        Ok(Self {
            header: required(sh.header, "header")?.try_into()?,
            commit: required(sh.commit, "commit")?.try_into()?,
        })
    }
}

impl From<&SignedHeader> for pb::SignedHeader {
    fn from(sh: &SignedHeader) -> Self {
        Self {
            header: Some((&sh.header).into()),
            commit: Some((&sh.commit).into()),
        }
    }
}

/// What a light client needs to verify one height.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct LightBlock {
    pub signed_header: SignedHeader,
    pub validator_set: ValidatorSet,
}

impl LightBlock {
    pub fn validate(&self, chain_id: impl AsRef<[u8]>) -> Result<()> {
        self.signed_header.validate(chain_id)?;
        self.validator_set.validate()?;
        ensure!(
            self.signed_header.header.validators_hash
                == self.validator_set.hash(),
            "header has another validator set hash"
        );
        Ok(())
    }
}

impl TryFrom<pb::LightBlock> for LightBlock {
    type Error = Error;
    fn try_from(lb: pb::LightBlock) -> Result<Self> {
        Ok(Self {
            signed_header: required(lb.signed_header, "signed header")?
                .try_into()?,
            validator_set: required(lb.validator_set, "validator set")?
                .try_into()?,
        })
    }
}

impl From<&LightBlock> for pb::LightBlock {
    fn from(lb: &LightBlock) -> Self {
        Self {
            signed_header: Some((&lb.signed_header).into()),
            validator_set: Some((&lb.validator_set).into()),
        }
    }
}

/// Two votes by one validator for different blocks in the same round.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DuplicateVoteEvidence {
    pub vote_a: Vote,
    pub vote_b: Vote,
    pub total_voting_power: i64,
    pub validator_power: i64,
    pub timestamp: Time,
}

impl DuplicateVoteEvidence {
    /// Puts the votes in the order that `validate` expects.
    pub fn new(
        vote1: Vote,
        vote2: Vote,
        block_time: Time,
        vals: &ValidatorSet,
    ) -> Result<Self> {
        let (_, val) = vals
            .get_by_address(&vote1.validator_address)
            .ok_or_else(|| Error::Invalid("voter is not a validator".into()))?;
        let ordered = vote1.block_id.key() < vote2.block_id.key();
        let (vote_a, vote_b) = if ordered {
            (vote1, vote2)
        } else {
            (vote2, vote1)
        };
        Ok(Self {
            vote_a,
            vote_b,
            total_voting_power: vals.total_voting_power(),
            validator_power: val.voting_power,
            timestamp: block_time,
        })
    }
}

/// A block that at least a third of a past validator set signed but that is
/// not on the chain.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct LightClientAttackEvidence {
    pub conflicting_block: LightBlock,
    /// The last height at which both chains had the same validators.
    pub common_height: i64,
    pub byzantine_validators: Vec<Validator>,
    /// Voting power at the common height.
    pub total_voting_power: i64,
    /// Block time at the common height.
    pub timestamp: Time,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Evidence {
    DuplicateVote(Box<DuplicateVoteEvidence>),
    LightClientAttack(Box<LightClientAttackEvidence>),
}

impl Evidence {
    pub fn height(&self) -> i64 {
        match self {
            Self::DuplicateVote(e) => e.vote_a.height,
            Self::LightClientAttack(e) => e.common_height,
        }
    }

    pub fn time(&self) -> Time {
        match self {
            Self::DuplicateVote(e) => e.timestamp,
            Self::LightClientAttack(e) => e.timestamp,
        }
    }

    /// The encoding that a block's evidence hash covers. It has no `Evidence`
    /// wrapper.
    pub fn encode(&self) -> Vec<u8> {
        match self {
            Self::DuplicateVote(e) => {
                pb::DuplicateVoteEvidence::from(&**e).encode_to_vec()
            }
            Self::LightClientAttack(e) => {
                pb::LightClientAttackEvidence::from(&**e).encode_to_vec()
            }
        }
    }

    /// Identifies this evidence in the pool.
    pub fn hash(&self) -> Hash {
        let hash = match self {
            Self::DuplicateVote(_) => merkle::sha256(&self.encode()),
            Self::LightClientAttack(e) => {
                // 31 bytes of the block hash, then a zero.
                let mut data =
                    e.conflicting_block.signed_header.header.hash().to_vec();
                data.resize(31, 0);
                data.push(0);
                push_varint(&mut data, e.common_height);
                merkle::sha256(&data)
            }
        };
        Bytes::copy_from_slice(&hash)
    }

    pub fn validate(&self) -> Result<()> {
        match self {
            Self::DuplicateVote(e) => {
                e.vote_a.validate()?;
                e.vote_b.validate()?;
                ensure!(
                    e.vote_a.block_id.key() < e.vote_b.block_id.key(),
                    "duplicate votes are in the wrong order"
                );
                Ok(())
            }
            Self::LightClientAttack(e) => {
                let header = &e.conflicting_block.signed_header.header;
                ensure!(
                    e.total_voting_power > 0,
                    "total voting power is not positive"
                );
                ensure!(e.common_height > 0, "common height is not positive");
                ensure!(
                    e.common_height <= header.height,
                    "common height {} is above the conflicting block's {}",
                    e.common_height,
                    header.height
                );
                e.conflicting_block.validate(&header.chain_id)
            }
        }
    }

    /// What the application receives: one entry per misbehaving validator.
    pub fn to_abci(&self) -> Vec<abci::Misbehavior> {
        let entry = |kind: abci::MisbehaviorType,
                     address: Bytes,
                     power,
                     total| abci::Misbehavior {
            r#type: kind as i32,
            validator: Some(abci::Validator { address, power }),
            height: self.height(),
            time: Some(self.time().into()),
            total_voting_power: total,
        };
        match self {
            Self::DuplicateVote(e) => vec![entry(
                abci::MisbehaviorType::DuplicateVote,
                e.vote_a.validator_address.clone(),
                e.validator_power,
                e.total_voting_power,
            )],
            Self::LightClientAttack(e) => e
                .byzantine_validators
                .iter()
                .map(|val| {
                    entry(
                        abci::MisbehaviorType::LightClientAttack,
                        Bytes::copy_from_slice(&val.pub_key.address()),
                        val.voting_power,
                        e.total_voting_power,
                    )
                })
                .collect(),
        }
    }
}

/// Go's `binary.PutVarint`, which is zigzag encoded.
pub(crate) fn push_varint(buf: &mut Vec<u8>, value: i64) {
    let mut rest = ((value << 1) ^ (value >> 63)) as u64;
    while rest >= 0x80 {
        buf.push(rest as u8 | 0x80);
        rest >>= 7;
    }
    buf.push(rest as u8);
}

/// `EvidenceHash` of a block.
pub fn evidence_hash(evidence: &[Evidence]) -> Hash {
    let leaves: Vec<_> = evidence.iter().map(Evidence::encode).collect();
    Bytes::copy_from_slice(&merkle::root(&leaves))
}

/// Bytes that the evidence takes in a block, which `max_bytes` limits.
pub fn evidence_size(evidence: &[Evidence]) -> i64 {
    let evidence = evidence.iter().map(Into::into).collect();
    pb::EvidenceList { evidence }.encoded_len() as i64
}

impl TryFrom<pb::Evidence> for Evidence {
    type Error = Error;
    fn try_from(e: pb::Evidence) -> Result<Self> {
        let evidence = match required(e.sum, "evidence")? {
            Sum::DuplicateVoteEvidence(e) => {
                Self::DuplicateVote(Box::new(DuplicateVoteEvidence {
                    vote_a: required(e.vote_a, "vote A")?.try_into()?,
                    vote_b: required(e.vote_b, "vote B")?.try_into()?,
                    total_voting_power: e.total_voting_power,
                    validator_power: e.validator_power,
                    timestamp: e.timestamp.try_into()?,
                }))
            }
            Sum::LightClientAttackEvidence(e) => {
                Self::LightClientAttack(Box::new(LightClientAttackEvidence {
                    conflicting_block: required(
                        e.conflicting_block,
                        "conflicting block",
                    )?
                    .try_into()?,
                    common_height: e.common_height,
                    byzantine_validators: e
                        .byzantine_validators
                        .into_iter()
                        .map(TryInto::try_into)
                        .collect::<Result<_>>()?,
                    total_voting_power: e.total_voting_power,
                    timestamp: e.timestamp.try_into()?,
                }))
            }
        };
        evidence.validate()?;
        Ok(evidence)
    }
}

impl From<&Evidence> for pb::Evidence {
    fn from(e: &Evidence) -> Self {
        let sum = match e {
            Evidence::DuplicateVote(e) => {
                Sum::DuplicateVoteEvidence((&**e).into())
            }
            Evidence::LightClientAttack(e) => {
                Sum::LightClientAttackEvidence((&**e).into())
            }
        };
        Self { sum: Some(sum) }
    }
}

impl From<&DuplicateVoteEvidence> for pb::DuplicateVoteEvidence {
    fn from(e: &DuplicateVoteEvidence) -> Self {
        Self {
            vote_a: Some((&e.vote_a).into()),
            vote_b: Some((&e.vote_b).into()),
            total_voting_power: e.total_voting_power,
            validator_power: e.validator_power,
            timestamp: Some(e.timestamp.into()),
        }
    }
}

impl From<&LightClientAttackEvidence> for pb::LightClientAttackEvidence {
    fn from(e: &LightClientAttackEvidence) -> Self {
        Self {
            conflicting_block: Some((&e.conflicting_block).into()),
            common_height: e.common_height,
            byzantine_validators: e
                .byzantine_validators
                .iter()
                .map(Into::into)
                .collect(),
            total_voting_power: e.total_voting_power,
            timestamp: Some(e.timestamp.into()),
        }
    }
}
