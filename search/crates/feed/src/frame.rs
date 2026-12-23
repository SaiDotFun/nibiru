//! Messages of the block stream, for either end of the socket. The package
//! comment of `bft/blockstream` describes the exchange.

use nibiru_search_codec::{decode_block, encode_block};
use nibiru_search_types::BlockRecord;

/// What a node sends. On the wire it is a type byte, a big-endian `u32` length
/// and the payload.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Frame {
    /// The highest committed height.
    Latest(u64),
    Block(Box<BlockRecord>),
    /// The node no longer has the next block. It may have this height.
    Pruned(u64),
    /// The node has another block at the client's height.
    Conflict(u64),
    /// Any other reason for ending the stream.
    Failed(String),
}

impl Frame {
    pub fn encode(&self) -> Vec<u8> {
        let (kind, payload) = match self {
            Frame::Latest(height) => (b'L', height.to_be_bytes().to_vec()),
            Frame::Block(block) => (b'B', encode_block(block)),
            Frame::Pruned(height) => (b'P', height.to_be_bytes().to_vec()),
            Frame::Conflict(height) => (b'C', height.to_be_bytes().to_vec()),
            Frame::Failed(why) => (b'E', why.clone().into_bytes()),
        };
        let size = u32::try_from(payload.len()).expect("a block is under 4 GiB");
        [&[kind], &size.to_be_bytes()[..], &payload].concat()
    }

    pub(crate) fn decode(kind: u8, payload: &[u8]) -> Result<Frame, String> {
        let height = || match payload.try_into() {
            Ok(bytes) => Ok(u64::from_be_bytes(bytes)),
            Err(_) => Err("a height is not 8 bytes".to_string()),
        };
        Ok(match kind {
            b'L' => Frame::Latest(height()?),
            b'B' => match decode_block(payload) {
                Ok(block) => Frame::Block(Box::new(block)),
                Err(e) => return Err(format!("unreadable block: {e}")),
            },
            b'P' => Frame::Pruned(height()?),
            b'C' => Frame::Conflict(height()?),
            b'E' => Frame::Failed(String::from_utf8_lossy(payload).into_owned()),
            _ => return Err(format!("unknown frame type {kind}")),
        })
    }
}
