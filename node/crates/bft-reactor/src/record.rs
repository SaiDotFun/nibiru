//! The machine's inputs as records of the consensus log.

use std::time::Duration;

use nibiru_bft_consensus::{Input, Step, Timeout};
use nibiru_bft_types::proto;
use nibiru_bft_wal::{Message, Record};

/// `None` for inputs that are not logged: answers and requests of this node.
pub(crate) fn from_input(input: &Input) -> Option<Record> {
    let (message, peer) = match input {
        Input::Proposal { proposal, peer } => {
            (Message::Proposal(proposal.clone()), peer)
        }
        Input::BlockPart {
            height,
            round,
            part,
            peer,
        } => (
            Message::BlockPart {
                height: *height,
                round: *round,
                part: part.clone(),
            },
            peer,
        ),
        Input::Vote { vote, peer } => (Message::Vote(vote.clone()), peer),
        Input::PeerMaj23 {
            height,
            round,
            vote_type,
            block_id,
            peer,
        } => {
            let message = Message::VoteSetMaj23 {
                height: *height,
                round: *round,
                vote_type: *vote_type,
                block_id: block_id.clone(),
            };
            let peer = peer.clone();
            return Some(Record::Message { message, peer });
        }
        Input::Timeout(t) => {
            return Some(Record::Timeout {
                duration: proto::Duration {
                    seconds: i64::try_from(t.duration.as_secs())
                        .unwrap_or(i64::MAX),
                    nanos: t.duration.subsec_nanos() as i32,
                },
                height: t.height,
                round: t.round,
                step: t.step as u8,
            })
        }
        _ => return None,
    };
    Some(Record::Message {
        message,
        peer: peer.clone().unwrap_or_default(),
    })
}

/// `None` for records that replay skips.
pub(crate) fn to_input(record: Record) -> Option<Input> {
    match record {
        Record::Message { message, peer } => {
            let peer = Some(peer).filter(|peer| !peer.is_empty());
            Some(match message {
                Message::VoteSetMaj23 {
                    height,
                    round,
                    vote_type,
                    block_id,
                } => Input::PeerMaj23 {
                    height,
                    round,
                    vote_type,
                    block_id,
                    peer: peer?,
                },
                Message::Proposal(proposal) => {
                    Input::Proposal { proposal, peer }
                }
                Message::BlockPart {
                    height,
                    round,
                    part,
                } => Input::BlockPart {
                    height,
                    round,
                    part,
                    peer,
                },
                Message::Vote(vote) => Input::Vote { vote, peer },
            })
        }
        Record::Timeout {
            height,
            round,
            step,
            ..
        } => Some(Input::Timeout(Timeout {
            // It has passed.
            duration: Duration::ZERO,
            height,
            round,
            step: Step::try_from(u32::from(step)).ok()?,
        })),
        Record::RoundState { .. } | Record::EndHeight(_) => None,
    }
}
