use super::*;
use tokio::io::{duplex, split, AsyncReadExt, AsyncWriteExt, DuplexStream};

async fn pair(
    buffer: usize,
) -> (
    SecretConnection<DuplexStream>,
    SecretConnection<DuplexStream>,
) {
    let (a, b) = duplex(buffer);
    let (ka, kb) = (PrivateKey::generate(), PrivateKey::generate());
    let (a, b) = tokio::join!(
        SecretConnection::handshake(a, &ka),
        SecretConnection::handshake(b, &kb)
    );
    let (a, b) = (a.unwrap(), b.unwrap());
    assert_eq!(a.remote_public_key(), kb.public());
    assert_eq!(b.remote_public_key(), ka.public());
    (a, b)
}

/// Large transfers both ways at once, over a pipe smaller than one frame.
#[tokio::test]
async fn carries_data_both_ways() {
    let (a, b) = pair(500).await;
    let sent: Vec<u8> = (0..300_000u32).map(|i| (i * 7) as u8).collect();
    let copy = |conn, data: Vec<u8>| async move {
        let (mut r, mut w) = split(conn);
        let write = async {
            w.write_all(&data).await.unwrap();
            w.shutdown().await.unwrap();
        };
        let mut got = Vec::new();
        let (_, read) = tokio::join!(write, r.read_to_end(&mut got));
        read.unwrap();
        got
    };
    let (got_a, got_b) =
        tokio::join!(copy(a, sent.clone()), copy(b, sent.clone()));
    assert!(got_a == sent && got_b == sent);
}

#[tokio::test]
async fn rejects_a_changed_frame() {
    let (mut a, mut b) = pair(8192).await;
    a.write_all(b"hello").await.unwrap();
    a.pending[3] ^= 1;
    a.flush().await.unwrap();
    let err = b.read_u8().await.unwrap_err();
    assert_eq!(err.kind(), ErrorKind::InvalidData);
}

#[tokio::test]
async fn reports_a_connection_cut_inside_a_frame() {
    let (mut a, mut b) = pair(8192).await;
    a.inner.write_all(&[0; 100]).await.unwrap();
    drop(a);
    let err = b.read(&mut [0; 10]).await.unwrap_err();
    assert_eq!(err.kind(), ErrorKind::UnexpectedEof);
}

#[tokio::test]
async fn rejects_a_low_order_key() {
    let (a, mut b) = duplex(8192);
    framing::write(&mut b, &vec![0u8; 32]).await.unwrap();
    let key = PrivateKey::generate();
    let err = SecretConnection::handshake(a, &key).await.err().unwrap();
    assert!(err.to_string().contains("low order"), "{err}");
}
