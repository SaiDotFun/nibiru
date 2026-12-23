//! Messages between consensus reactors: `bft/consensus/msgs.go` and the
//! checks in `reactor.go`.

use nibiru_bft_consensus::Step;
use nibiru_bft_types::proto::{consensus as pb, Message as _};
use nibiru_bft_types::*;

pub const STATE_CHANNEL: u8 = 0x20;
pub const DATA_CHANNEL: u8 = 0x21;
pub const VOTE_CHANNEL: u8 = 0x22;
pub const VOTE_SET_BITS_CHANNEL: u8 = 0x23;

/// 1 MiB, on every channel.
pub const MAX_MESSAGE_SIZE: usize = 1 << 20;
/// The most validators whose votes a message can list.
pub const MAX_VOTES: usize = 10_000;

/// A message that passed `ValidateBasic`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Message {
    NewRoundStep(NewRoundStep),
    /// The sender collects or has a block that +2/3 voted for.
    NewValidBlock {
        height: i64,
        round: i32,
        header: PartSetHeader,
        /// The parts that it has.
        parts: BitArray,
        is_commit: bool,
    },
    Proposal(Proposal),
    /// The prevotes that the sender has from the proposal's POL round.
    ProposalPol {
        height: i64,
        pol_round: i32,
        votes: BitArray,
    },
    BlockPart {
        height: i64,
        round: i32,
        part: Part,
    },
    Vote(Vote),
    HasVote {
        height: i64,
        round: i32,
        vote_type: VoteType,
        index: i32,
    },
    /// The sender saw +2/3 votes for this block.
    VoteSetMaj23 {
        height: i64,
        round: i32,
        vote_type: VoteType,
        block_id: BlockId,
    },
    /// The votes that the sender has for this block.
    VoteSetBits {
        height: i64,
        round: i32,
        vote_type: VoteType,
        block_id: BlockId,
        votes: BitArray,
    },
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct NewRoundStep {
    pub height: i64,
    pub round: i32,
    pub step: Step,
    pub seconds_since_start: i64,
    /// -1 at the initial height.
    pub last_commit_round: i32,
}

impl NewRoundStep {
    /// The part of the check that needs the chain's first height.
    pub fn validate_height(
        &self,
        initial_height: i64,
    ) -> std::result::Result<(), MessageError> {
        let ok = match self.height.cmp(&initial_height) {
            std::cmp::Ordering::Less => false,
            std::cmp::Ordering::Equal => self.last_commit_round == -1,
            std::cmp::Ordering::Greater => self.last_commit_round >= 0,
        };
        if ok {
            Ok(())
        } else {
            Err(MessageError::Invalid("height or last commit round"))
        }
    }
}

/// The peer that sent it must be disconnected.
#[derive(Debug, thiserror::Error)]
pub enum MessageError {
    #[error("not a consensus message")]
    Unknown,
    #[error("invalid {0}")]
    Invalid(&'static str),
    #[error(transparent)]
    Type(#[from] Error),
    #[error(transparent)]
    Decode(#[from] prost::DecodeError),
}

type Checked<T> = std::result::Result<T, MessageError>;

fn not_negative(number: impl Into<i64>, what: &'static str) -> Checked<()> {
    if number.into() < 0 {
        Err(MessageError::Invalid(what))
    } else {
        Ok(())
    }
}

fn bits(
    bits: Option<proto::libs::bits::BitArray>,
    max: usize,
) -> Checked<BitArray> {
    let bits = BitArray::try_from(bits.unwrap_or_default())?;
    if bits.size() > max {
        Err(MessageError::Invalid("bit array size"))
    } else {
        Ok(bits)
    }
}

impl Message {
    pub fn decode(bytes: Bytes) -> Checked<Self> {
        use pb::message::Sum;
        // This also copies what it keeps. A field that shares the buffer of a
        // padded message would keep all of it in memory.
        let message = match proto::decode::<pb::Message>(bytes)?
            .sum
            .ok_or(MessageError::Unknown)?
        {
            Sum::NewRoundStep(m) => {
                not_negative(m.height, "height")?;
                not_negative(m.round, "round")?;
                if m.last_commit_round < -1 {
                    return Err(MessageError::Invalid("last commit round"));
                }
                Self::NewRoundStep(NewRoundStep {
                    height: m.height,
                    round: m.round,
                    step: m
                        .step
                        .try_into()
                        .map_err(|_| MessageError::Invalid("step"))?,
                    seconds_since_start: m.seconds_since_start_time,
                    last_commit_round: m.last_commit_round,
                })
            }
            Sum::NewValidBlock(m) => {
                not_negative(m.height, "height")?;
                not_negative(m.round, "round")?;
                let header = PartSetHeader::try_from(m.block_part_set_header)?;
                let parts = bits(m.block_parts, MAX_BLOCK_PARTS as usize)?;
                if parts.size() == 0 || parts.size() != header.total as usize {
                    return Err(MessageError::Invalid("number of block parts"));
                }
                Self::NewValidBlock {
                    height: m.height,
                    round: m.round,
                    header,
                    parts,
                    is_commit: m.is_commit,
                }
            }
            Sum::Proposal(m) => {
                Self::Proposal(m.proposal.unwrap_or_default().try_into()?)
            }
            Sum::ProposalPol(m) => {
                not_negative(m.height, "height")?;
                not_negative(m.proposal_pol_round, "POL round")?;
                let votes = bits(m.proposal_pol, MAX_VOTES)?;
                if votes.size() == 0 {
                    return Err(MessageError::Invalid("POL votes"));
                }
                Self::ProposalPol {
                    height: m.height,
                    pol_round: m.proposal_pol_round,
                    votes,
                }
            }
            Sum::BlockPart(m) => {
                not_negative(m.height, "height")?;
                not_negative(m.round, "round")?;
                let part = m.part.unwrap_or_default().try_into()?;
                Self::BlockPart {
                    height: m.height,
                    round: m.round,
                    part,
                }
            }
            Sum::Vote(m) => Self::Vote(
                m.vote.ok_or(MessageError::Invalid("vote"))?.try_into()?,
            ),
            Sum::HasVote(m) => {
                not_negative(m.height, "height")?;
                not_negative(m.round, "round")?;
                not_negative(m.index, "index")?;
                let vote_type = m.r#type.try_into()?;
                Self::HasVote {
                    height: m.height,
                    round: m.round,
                    vote_type,
                    index: m.index,
                }
            }
            Sum::VoteSetMaj23(m) => {
                not_negative(m.height, "height")?;
                not_negative(m.round, "round")?;
                Self::VoteSetMaj23 {
                    height: m.height,
                    round: m.round,
                    vote_type: m.r#type.try_into()?,
                    block_id: m.block_id.try_into()?,
                }
            }
            Sum::VoteSetBits(m) => {
                not_negative(m.height, "height")?;
                Self::VoteSetBits {
                    height: m.height,
                    round: m.round,
                    vote_type: m.r#type.try_into()?,
                    block_id: m.block_id.try_into()?,
                    votes: bits(m.votes, MAX_VOTES)?,
                }
            }
        };
        Ok(message)
    }

    pub fn encode(&self) -> Bytes {
        use pb::message::Sum;
        let sum = match self {
            Self::NewRoundStep(m) => Sum::NewRoundStep(pb::NewRoundStep {
                height: m.height,
                round: m.round,
                step: m.step as u32,
                seconds_since_start_time: m.seconds_since_start,
                last_commit_round: m.last_commit_round,
            }),
            Self::NewValidBlock {
                height,
                round,
                header,
                parts,
                is_commit,
            } => Sum::NewValidBlock(pb::NewValidBlock {
                height: *height,
                round: *round,
                block_part_set_header: Some(header.into()),
                block_parts: parts.into(),
                is_commit: *is_commit,
            }),
            Self::Proposal(p) => Sum::Proposal(pb::Proposal {
                proposal: Some(p.into()),
            }),
            Self::ProposalPol {
                height,
                pol_round,
                votes,
            } => Sum::ProposalPol(pb::ProposalPol {
                height: *height,
                proposal_pol_round: *pol_round,
                proposal_pol: Some(Option::from(votes).unwrap_or_default()),
            }),
            Self::BlockPart {
                height,
                round,
                part,
            } => Sum::BlockPart(pb::BlockPart {
                height: *height,
                round: *round,
                part: Some(part.into()),
            }),
            Self::Vote(vote) => Sum::Vote(pb::Vote {
                vote: Some(vote.into()),
            }),
            Self::HasVote {
                height,
                round,
                vote_type,
                index,
            } => Sum::HasVote(pb::HasVote {
                height: *height,
                round: *round,
                r#type: *vote_type as i32,
                index: *index,
            }),
            Self::VoteSetMaj23 {
                height,
                round,
                vote_type,
                block_id,
            } => Sum::VoteSetMaj23(pb::VoteSetMaj23 {
                height: *height,
                round: *round,
                r#type: *vote_type as i32,
                block_id: Some(block_id.into()),
            }),
            Self::VoteSetBits {
                height,
                round,
                vote_type,
                block_id,
                votes,
            } => Sum::VoteSetBits(pb::VoteSetBits {
                height: *height,
                round: *round,
                r#type: *vote_type as i32,
                block_id: Some(block_id.into()),
                votes: Some(Option::from(votes).unwrap_or_default()),
            }),
        };
        pb::Message { sum: Some(sum) }.encode_to_vec().into()
    }
}

#[cfg(test)]
#[path = "message_test.rs"]
mod tests;
