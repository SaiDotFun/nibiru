//! Protobuf messages prefixed with their varint length, as in
//! `bft/libs/protoio`.

use std::io::{Error, ErrorKind, Result};

use prost::{Message, Name};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};

/// Reads one message, decoded by the rules of the Go code. See
/// [`read_bytes`].
pub async fn read<M: Message + Name + Default>(
    r: &mut (impl AsyncRead + Unpin),
    max: usize,
) -> Result<(M, usize)> {
    let (buf, total) = read_bytes(r, max).await?;
    let msg = nibiru_bft_proto::decode(buf).map_err(invalid)?;
    Ok((msg, total))
}

/// Reads one encoded message of at most `max` bytes. Also returns the bytes
/// consumed, prefix included. Reads the prefix byte by byte so that nothing
/// after the message is taken; wrap raw sockets in a `BufReader`.
pub(crate) async fn read_bytes(
    r: &mut (impl AsyncRead + Unpin),
    max: usize,
) -> Result<(Vec<u8>, usize)> {
    let mut len = 0u64;
    let mut prefix = 0;
    loop {
        let byte = r.read_u8().await?;
        // Ten bytes hold a u64, and the tenth may only carry its top bit.
        if prefix == 9 && byte > 1 {
            return Err(invalid("message length overflows"));
        }
        len |= u64::from(byte & 0x7f) << (7 * prefix);
        prefix += 1;
        if byte & 0x80 == 0 {
            break;
        }
    }
    if len > max as u64 {
        return Err(invalid(format!(
            "message exceeds max size ({len} > {max})"
        )));
    }
    let mut buf = vec![0; len as usize];
    r.read_exact(&mut buf).await?;
    let total = prefix + buf.len();
    Ok((buf, total))
}

/// Writes one message and flushes it.
pub async fn write(
    w: &mut (impl AsyncWrite + Unpin),
    msg: &impl Message,
) -> Result<()> {
    w.write_all(&msg.encode_length_delimited_to_vec()).await?;
    w.flush().await
}

pub(crate) fn invalid(
    err: impl Into<Box<dyn std::error::Error + Send + Sync>>,
) -> Error {
    Error::new(ErrorKind::InvalidData, err)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn reads_one_message_and_leaves_the_rest() {
        let msg = vec![7u8; 300];
        let mut wire = msg.encode_length_delimited_to_vec();
        let size = wire.len();
        wire.push(42);
        let mut r = wire.as_slice();
        assert_eq!(
            read_bytes(&mut r, 303).await.unwrap(),
            (msg.encode_to_vec(), size)
        );
        assert_eq!(r, [42]);
    }

    #[tokio::test]
    async fn rejects_bad_lengths() {
        for wire in [
            vec![0xff; 11],
            vec![0xe8, 0x07],
            vec![0xff; 9].into_iter().chain([2]).collect(),
        ] {
            let err = read_bytes(&mut wire.as_slice(), 999).await.unwrap_err();
            assert_eq!(err.kind(), ErrorKind::InvalidData, "{wire:x?}");
        }
        let err = read_bytes(&mut [5u8, 1].as_slice(), 10).await.unwrap_err();
        assert_eq!(err.kind(), ErrorKind::UnexpectedEof);
    }
}
