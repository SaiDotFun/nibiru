use nibiru_bft_types::proto::consensus::{self as pb, message, wal_message};
use nibiru_bft_types::proto::{decode, types as pbt, Duration, Message as _};
use nibiru_bft_types::{BlockId, Part, Proposal, Time, Vote, VoteType};

use crate::{Error, Result};

/// The largest record, 24 bytes more than the largest consensus message.
pub(crate) const MAX_RECORD: usize = 1024 * 1024 + 24;

/// One line of the log.
#[derive(Clone, Debug, PartialEq)]
pub struct Entry {
    /// When it was written. Only for people who read the log.
    pub time: Time,
    pub record: Record,
}

#[derive(Clone, Debug, PartialEq)]
pub enum Record {
    /// The machine entered this step. Replay ignores it.
    RoundState {
        height: i64,
        round: i32,
        step: String,
    },
    /// `peer` is empty for this node's own messages.
    Message { message: Message, peer: String },
    /// The duration may be negative: the time left when it was scheduled.
    Timeout {
        duration: Duration,
        height: i64,
        round: i32,
        step: u8,
    },
    /// The block at this height is saved. The next height starts here.
    EndHeight(i64),
}

#[derive(Clone, Debug, PartialEq)]
pub enum Message {
    Proposal(Proposal),
    BlockPart {
        height: i64,
        round: i32,
        part: Part,
    },
    Vote(Vote),
    /// A peer says that it saw +2/3 votes for this block, or for nil.
    VoteSetMaj23 {
        height: i64,
        round: i32,
        vote_type: VoteType,
        block_id: BlockId,
    },
}

impl Entry {
    /// CRC-32C and length, both big-endian, then the protobuf message.
    pub(crate) fn encode(&self) -> Result<Vec<u8>> {
        let sum = match self.record.clone() {
            Record::RoundState {
                height,
                round,
                step,
            } => {
                wal_message::Sum::EventDataRoundState(pbt::EventDataRoundState {
                    height,
                    round,
                    step,
                })
            }
            Record::Message { message, peer } => {
                let sum = match message {
                    Message::Proposal(p) => {
                        message::Sum::Proposal(pb::Proposal {
                            proposal: Some((&p).into()),
                        })
                    }
                    Message::BlockPart {
                        height,
                        round,
                        part,
                    } => message::Sum::BlockPart(pb::BlockPart {
                        height,
                        round,
                        part: Some((&part).into()),
                    }),
                    Message::Vote(v) => message::Sum::Vote(pb::Vote {
                        vote: Some((&v).into()),
                    }),
                    Message::VoteSetMaj23 {
                        height,
                        round,
                        vote_type,
                        block_id,
                    } => message::Sum::VoteSetMaj23(pb::VoteSetMaj23 {
                        height,
                        round,
                        r#type: vote_type as i32,
                        block_id: Some((&block_id).into()),
                    }),
                };
                wal_message::Sum::MsgInfo(pb::MsgInfo {
                    msg: Some(pb::Message { sum: Some(sum) }),
                    peer_id: peer,
                })
            }
            Record::Timeout {
                duration,
                height,
                round,
                step,
            } => wal_message::Sum::TimeoutInfo(pb::TimeoutInfo {
                duration: Some(duration),
                height,
                round,
                step: step.into(),
            }),
            Record::EndHeight(height) => {
                wal_message::Sum::EndHeight(pb::EndHeight { height })
            }
        };
        let data = pb::TimedWalMessage {
            time: Some(self.time.into()),
            msg: Some(pb::WalMessage { sum: Some(sum) }),
        }
        .encode_to_vec();
        if data.len() > MAX_RECORD {
            return Err(Error::TooLarge(data.len()));
        }
        let mut out = Vec::with_capacity(8 + data.len());
        out.extend(crc32c(&data).to_be_bytes());
        out.extend((data.len() as u32).to_be_bytes());
        out.extend(data);
        Ok(out)
    }

    /// Decodes a record without its checksum and length.
    pub(crate) fn decode(data: &[u8]) -> Result<Self> {
        let entry = decode::<pb::TimedWalMessage>(data).map_err(corrupted)?;
        let sum = entry.msg.and_then(|m| m.sum).ok_or_else(empty)?;
        let record = match sum {
            wal_message::Sum::EventDataRoundState(s) => Record::RoundState {
                height: s.height,
                round: s.round,
                step: s.step,
            },
            wal_message::Sum::MsgInfo(info) => {
                let sum = info.msg.and_then(|m| m.sum).ok_or_else(empty)?;
                let message = match sum {
                    message::Sum::Proposal(p) => Message::Proposal(
                        p.proposal
                            .ok_or_else(empty)?
                            .try_into()
                            .map_err(corrupted)?,
                    ),
                    message::Sum::BlockPart(p) => Message::BlockPart {
                        height: p.height,
                        round: p.round,
                        part: p
                            .part
                            .ok_or_else(empty)?
                            .try_into()
                            .map_err(corrupted)?,
                    },
                    message::Sum::Vote(v) => Message::Vote(
                        v.vote
                            .ok_or_else(empty)?
                            .try_into()
                            .map_err(corrupted)?,
                    ),
                    message::Sum::VoteSetMaj23(m) => Message::VoteSetMaj23 {
                        height: m.height,
                        round: m.round,
                        vote_type: m.r#type.try_into().map_err(corrupted)?,
                        block_id: m.block_id.try_into().map_err(corrupted)?,
                    },
                    _ => return Err(corrupted("not a logged message")),
                };
                Record::Message {
                    message,
                    peer: info.peer_id,
                }
            }
            wal_message::Sum::TimeoutInfo(t) => Record::Timeout {
                duration: t.duration.unwrap_or_default(),
                height: t.height,
                round: t.round,
                step: t.step.try_into().map_err(corrupted)?,
            },
            wal_message::Sum::EndHeight(e) => Record::EndHeight(e.height),
        };
        Ok(Self {
            time: entry.time.try_into().map_err(corrupted)?,
            record,
        })
    }
}

pub(crate) fn corrupted(reason: impl ToString) -> Error {
    Error::Corrupted(reason.to_string())
}

fn empty() -> Error {
    corrupted("record is empty")
}

pub(crate) fn crc32c(data: &[u8]) -> u32 {
    const TABLE: [u32; 256] = {
        let mut table = [0; 256];
        let mut i = 0;
        while i < 256 {
            let mut crc = i as u32;
            let mut bit = 0;
            while bit < 8 {
                crc = (crc >> 1) ^ (0x82f6_3b78 * (crc & 1));
                bit += 1;
            }
            table[i] = crc;
            i += 1;
        }
        table
    };
    !data.iter().fold(!0, |crc, byte| {
        (crc >> 8) ^ TABLE[(crc as u8 ^ byte) as usize]
    })
}
