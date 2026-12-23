//! The messages of channels 0x60 and 0x61.

use nibiru_bft::BoxError;
use nibiru_bft_p2p::ChannelDescriptor;
use nibiru_bft_types::proto::statesync::{message::Sum, Message};
use nibiru_bft_types::proto::{decode, Message as _};
use nibiru_bft_types::Bytes;

/// Register both channels together with the switch.
pub const SNAPSHOT_CHANNEL: ChannelDescriptor = ChannelDescriptor {
    id: 0x60,
    priority: 5,
    send_queue: 10,
    max_message: 4_000_000,
};
pub const CHUNK_CHANNEL: ChannelDescriptor = ChannelDescriptor {
    id: 0x61,
    priority: 3,
    send_queue: 10,
    max_message: 16_000_000,
};

pub(crate) fn encode(sum: Sum) -> Bytes {
    Message { sum: Some(sum) }.encode_to_vec().into()
}

/// Decodes and checks a message. An error is the peer's fault.
pub(crate) fn read(bytes: Bytes, max_chunks: u32) -> Result<Sum, BoxError> {
    let sum = decode::<Message>(bytes)?.sum.ok_or("empty message")?;
    let height = match &sum {
        Sum::SnapshotsRequest(_) => return Ok(sum),
        Sum::SnapshotsResponse(m) => {
            if m.hash.is_empty() {
                return Err("snapshot has no hash".into());
            }
            if !(1..=max_chunks).contains(&m.chunks) {
                let n = m.chunks;
                return Err(format!("snapshot has {n} chunks").into());
            }
            m.height
        }
        Sum::ChunkRequest(m) => m.height,
        Sum::ChunkResponse(m) => {
            if m.missing != m.chunk.is_empty() {
                return Err("chunk must be either missing or not empty".into());
            }
            m.height
        }
    };
    if height == 0 {
        return Err("height is 0".into());
    }
    Ok(sum)
}

#[cfg(test)]
mod tests {
    use nibiru_bft_types::proto::statesync::*;

    use super::*;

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
            if reactor != "statesync" {
                continue;
            }
            let ours = read(bytes.into(), 100_000).is_ok();
            assert_eq!(ours, outcome == "accept", "{change}");
            *(if ours { &mut accepted } else { &mut refused }) += 1;
        }
        assert!(accepted > 20 && refused > 10, "{accepted}, {refused}");
    }

    #[test]
    fn refuses_impossible_messages() {
        let snapshot = SnapshotsResponse {
            height: 1,
            format: 2,
            chunks: 7,
            hash: "hash".into(),
            metadata: Bytes::new(),
        };
        let chunk = ChunkResponse {
            height: 1,
            format: 2,
            index: 3,
            chunk: "chunk".into(),
            missing: false,
        };
        let request = ChunkRequest {
            height: 1,
            format: 0,
            index: 0,
        };
        let missing = ChunkResponse {
            chunk: Bytes::new(),
            missing: true,
            ..chunk.clone()
        };
        for good in [
            Sum::SnapshotsRequest(SnapshotsRequest {}),
            Sum::SnapshotsResponse(snapshot.clone()),
            Sum::ChunkRequest(request),
            Sum::ChunkResponse(chunk.clone()),
            Sum::ChunkResponse(missing.clone()),
        ] {
            assert_eq!(read(encode(good.clone()), 7).unwrap(), good);
        }
        for bad in [
            Sum::SnapshotsResponse(SnapshotsResponse {
                height: 0,
                ..snapshot.clone()
            }),
            Sum::SnapshotsResponse(SnapshotsResponse {
                hash: Bytes::new(),
                ..snapshot.clone()
            }),
            Sum::SnapshotsResponse(SnapshotsResponse {
                chunks: 0,
                ..snapshot.clone()
            }),
            Sum::SnapshotsResponse(SnapshotsResponse {
                chunks: 8,
                ..snapshot
            }),
            Sum::ChunkRequest(ChunkRequest {
                height: 0,
                format: 0,
                index: 0,
            }),
            Sum::ChunkResponse(ChunkResponse {
                height: 0,
                ..chunk.clone()
            }),
            Sum::ChunkResponse(ChunkResponse {
                missing: true,
                ..chunk
            }),
            Sum::ChunkResponse(ChunkResponse {
                missing: false,
                ..missing
            }),
        ] {
            assert!(read(encode(bad.clone()), 7).is_err(), "{bad:?}");
        }
        assert!(read(Bytes::new(), 7).is_err());
    }
}
