//! The messages of channel 0x40.

use nibiru_bft_p2p::ChannelDescriptor;
use nibiru_bft_types::proto::blocksync::{self as pb, message::Sum};
use nibiru_bft_types::proto::{decode, skip, varint};
use nibiru_bft_types::{Block, Bytes, Error, ExtendedCommit, MAX_BLOCK_SIZE};
use prost::{DecodeError, Message as _};

/// Register this with the switch to get the events for [`crate::follow`].
pub const CHANNEL: ChannelDescriptor = ChannelDescriptor {
    id: 0x40,
    priority: 5,
    // A peer asks for at most 20 blocks at once, and so do we.
    send_queue: 64,
    max_message: MAX_BLOCK_SIZE as usize + 5,
};

/// Signatures that one commit may have.
const MAX_SIGNATURES: usize = 10_000;

#[derive(Debug)]
pub(crate) enum Message {
    BlockRequest(i64),
    NoBlock(i64),
    Block(Box<Block>, Option<ExtendedCommit>),
    StatusRequest,
    Status { base: i64, height: i64 },
}

impl Message {
    /// Decodes and checks a message. Call [`block_height`] first.
    pub fn decode(bytes: Bytes) -> Result<Self, Error> {
        let bad = |what: String| Err(Error::Invalid(what));
        let sum = decode::<pb::Message>(bytes)
            .map_err(|e| Error::Invalid(e.to_string()))?
            .sum;
        Ok(match sum {
            None => return bad("empty block sync message".into()),
            Some(Sum::BlockRequest(m)) if m.height >= 0 => {
                Self::BlockRequest(m.height)
            }
            Some(Sum::NoBlockResponse(m)) if m.height >= 0 => {
                Self::NoBlock(m.height)
            }
            Some(Sum::BlockResponse(m)) => {
                let Some(block) = m.block else {
                    return bad("block response without a block".into());
                };
                let commit =
                    m.ext_commit.map(ExtendedCommit::try_from).transpose()?;
                Self::Block(Box::new(block.try_into()?), commit)
            }
            Some(Sum::StatusRequest(_)) => Self::StatusRequest,
            Some(Sum::StatusResponse(m))
                if 0 <= m.base && m.base <= m.height =>
            {
                Self::Status {
                    base: m.base,
                    height: m.height,
                }
            }
            Some(other) => {
                return bad(format!("impossible height in {other:?}"))
            }
        })
    }

    pub fn encode(&self) -> Bytes {
        let sum = match self {
            Self::BlockRequest(height) => {
                Sum::BlockRequest(pb::BlockRequest { height: *height })
            }
            Self::NoBlock(height) => {
                Sum::NoBlockResponse(pb::NoBlockResponse { height: *height })
            }
            Self::Block(block, commit) => {
                Sum::BlockResponse(pb::BlockResponse {
                    block: Some((&**block).into()),
                    ext_commit: commit.as_ref().map(Into::into),
                })
            }
            Self::StatusRequest => Sum::StatusRequest(pb::StatusRequest {}),
            Self::Status { base, height } => {
                Sum::StatusResponse(pb::StatusResponse {
                    height: *height,
                    base: *base,
                })
            }
        };
        pb::Message { sum: Some(sum) }.encode_to_vec().into()
    }
}

/// The height of the block in a message, if it holds one. Reads the encoded
/// message without allocating, and refuses one that would decode to far more
/// memory than its size.
pub(crate) fn block_height(message: &[u8]) -> Result<Option<i64>, DecodeError> {
    const BLOCK_RESPONSE: i32 = 3;
    let mut found = false;
    each(message, &[BLOCK_RESPONSE], &mut |_| found = true)?;
    if !found {
        return Ok(None);
    }
    // Block, last commit, signatures. Then extended commit, signatures.
    for path in [&[BLOCK_RESPONSE, 1, 4, 4][..], &[BLOCK_RESPONSE, 2, 4]] {
        let mut signatures = 0;
        each(message, path, &mut |_| signatures += 1)?;
        if signatures > MAX_SIGNATURES {
            return Err(DecodeError::new(format!(
                "commit with {signatures} signatures"
            )));
        }
    }
    // Block, header, height.
    let mut height = 0;
    each(message, &[BLOCK_RESPONSE, 1, 1, 3], &mut |value| {
        height = value as i64
    })?;
    Ok(Some(height))
}

/// Visits each field at the end of a path of field numbers. Passes the value
/// of an integer and the length of anything else. Reads by the rules of
/// [`decode`], which also judges fields of a wrong type.
fn each(
    mut buf: &[u8],
    path: &[i32],
    visit: &mut dyn FnMut(u64),
) -> Result<(), DecodeError> {
    while !buf.is_empty() {
        let field = buf;
        let key = varint(&mut buf)?;
        // Field numbers have 32 bits.
        match ((key >> 3) as i32, key & 7, path) {
            (number, 2, [first, rest @ ..]) if number == *first => {
                let len = varint(&mut buf)?;
                let end =
                    usize::try_from(len).ok().filter(|&end| end <= buf.len());
                let end =
                    end.ok_or_else(|| DecodeError::new("field is cut off"))?;
                let (value, after) = buf.split_at(end);
                buf = after;
                match rest {
                    [] => visit(len),
                    _ => each(value, rest, visit)?,
                }
            }
            (number, 0, [last]) if number == *last => visit(varint(&mut buf)?),
            _ => {
                buf = field;
                skip(&mut buf)?;
            }
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    /// From Go's `TestBlocksyncMessageVectors`.
    const BLOCK: &str = "1a700a6e0a5b0a02080b1803220b088092b8c398feffffff012a0212003a20c4da88e876062aa1543400d50d0eaa0dac88096057949cfb7bca7f3a48c04bf96a20e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855120d0a0b48656c6c6f20576f726c641a00";

    fn unhex(s: &str) -> Bytes {
        hex::decode(s).unwrap().into()
    }

    #[test]
    fn encodes_like_go() {
        let max = i64::MAX;
        for (message, want) in [
            (Message::BlockRequest(1), "0a020801"),
            (Message::BlockRequest(max), "0a0a08ffffffffffffffff7f"),
            (Message::NoBlock(1), "12020801"),
            (Message::NoBlock(max), "120a08ffffffffffffffff7f"),
            (Message::StatusRequest, "2200"),
            (
                Message::Status {
                    base: max,
                    height: max,
                },
                "2a1408ffffffffffffffff7f10ffffffffffffffff7f",
            ),
        ] {
            assert_eq!(hex::encode(message.encode()), want);
            let decoded = Message::decode(unhex(want)).unwrap();
            assert_eq!(decoded.encode(), unhex(want));
        }
        let block = pb::Message::decode(unhex(BLOCK)).unwrap();
        assert_eq!(hex::encode(block.encode_to_vec()), BLOCK);
    }

    #[test]
    fn refuses_impossible_messages() {
        // Empty, base above height, negative height, block response without a block.
        for bad in ["", "2a0408011002", "0a0b08ffffffffffffffffff01", "1a00"] {
            assert!(Message::decode(unhex(bad)).is_err(), "{bad}");
        }
    }

    #[test]
    fn reads_the_height_before_decoding() {
        assert_eq!(block_height(&unhex(BLOCK)).unwrap(), Some(3));
        assert_eq!(block_height(&unhex("0a020801")).unwrap(), None);
        assert!(block_height(&unhex(BLOCK)[..50]).is_err());
    }

    #[test]
    fn reads_the_height_by_the_rules_of_the_decoder() {
        // The key of the block response, with a bit that Go drops.
        let longer = format!("9a8080808001{}", &BLOCK[2..]);
        assert_eq!(block_height(&unhex(&longer)).unwrap(), Some(3));
        let read = |text| decode::<pb::Message>(unhex(text)).unwrap();
        assert_eq!(read(&longer), read(BLOCK));
    }

    /// See `bft-proto/testdata/messages` for the format.
    #[test]
    fn accepts_the_messages_that_go_accepts() {
        let lines = include_str!("../../bft-proto/testdata/messages.txt");
        let (mut accepted, mut refused) = (0, 0);
        for line in lines.lines() {
            let mut fields = line.splitn(4, ' ');
            let mut field = || fields.next().unwrap();
            let (reactor, outcome) = (field(), field());
            let (bytes, change) = (hex::decode(field()).unwrap(), field());
            if reactor != "blocksync" {
                continue;
            }
            let height = block_height(&bytes);
            let ours = height.is_ok() && Message::decode(bytes.into()).is_ok();
            assert_eq!(ours, outcome == "accept", "{change}");
            *(if ours { &mut accepted } else { &mut refused }) += 1;
        }
        assert!(accepted > 100 && refused > 100, "{accepted}, {refused}");
    }

    #[test]
    fn refuses_too_many_signatures() {
        let message = |count| {
            let signatures = vec![Default::default(); count];
            let last_commit = nibiru_bft_types::proto::types::Commit {
                signatures,
                ..Default::default()
            };
            let block = nibiru_bft_types::proto::types::Block {
                last_commit: Some(last_commit),
                ..Default::default()
            };
            let response = pb::BlockResponse {
                block: Some(block),
                ext_commit: None,
            };
            pb::Message {
                sum: Some(Sum::BlockResponse(response)),
            }
            .encode_to_vec()
        };
        assert_eq!(block_height(&message(MAX_SIGNATURES)).unwrap(), Some(0));
        assert!(block_height(&message(MAX_SIGNATURES + 1)).is_err());
    }
}
