use std::io::{ErrorKind, Result};
use std::pin::Pin;
use std::task::{ready, Context, Poll};

use chacha20poly1305::{AeadInPlace, ChaCha20Poly1305, KeyInit, Tag};
use hkdf::Hkdf;
use merlin::Transcript;
use nibiru_bft_proto::{decode, p2p::AuthSigMessage, Message};
use sha2::Sha256;
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use x25519_dalek::{EphemeralSecret, PublicKey as EphemeralKey};

use crate::framing::{self, invalid};
use crate::{PrivateKey, PublicKey};

const LEN_SIZE: usize = 4;
const MAX_DATA: usize = 1024;
const FRAME: usize = LEN_SIZE + MAX_DATA;
const SEALED_FRAME: usize = FRAME + 16;
/// Sealed bytes held before a write has to wait for the socket.
const MAX_PENDING: usize = 64 * SEALED_FRAME;
/// Both handshake messages are about 100 bytes at most.
const MAX_HANDSHAKE_MSG: usize = 1024;

/// An encrypted stream to a peer that has proven its public key.
///
/// The caller must compare [`Self::remote_public_key`] with the node ID it
/// expects. Every frame on the wire is 1044 bytes, however little it carries,
/// so callers should batch small writes. Written data may stay in memory until
/// `flush`.
pub struct SecretConnection<S> {
    inner: S,
    remote: PublicKey,
    recv: Cipher,
    send: Cipher,
    frame: Box<[u8; SEALED_FRAME]>,
    /// Bytes of `frame` read from the socket so far.
    frame_len: usize,
    /// Decrypted bytes in `frame` that the caller has not taken yet.
    plain: std::ops::Range<usize>,
    pending: Vec<u8>,
    /// Bytes of `pending` already written to the socket.
    sent: usize,
}

struct Cipher {
    aead: ChaCha20Poly1305,
    counter: u64,
}

impl Cipher {
    fn new(key: &[u8]) -> Self {
        let aead = ChaCha20Poly1305::new(key.into());
        Self { aead, counter: 0 }
    }

    /// Returns this frame's nonce and moves on. A nonce is never used twice.
    fn next_nonce(&mut self) -> Result<[u8; 12]> {
        let mut nonce = [0; 12];
        nonce[4..].copy_from_slice(&self.counter.to_le_bytes());
        self.counter = self
            .counter
            .checked_add(1)
            .ok_or_else(|| invalid("connection used every nonce"))?;
        Ok(nonce)
    }
}

impl<S: AsyncRead + AsyncWrite + Unpin> SecretConnection<S> {
    /// Runs the handshake as either side; the protocol is symmetric. It has no
    /// timeout of its own.
    pub async fn handshake(mut inner: S, key: &PrivateKey) -> Result<Self> {
        let secret = EphemeralSecret::random_from_rng(rand::rngs::OsRng);
        let local = EphemeralKey::from(&secret).to_bytes();
        // `Vec<u8>` encodes as google.protobuf.BytesValue.
        let remote = exchange(&mut inner, &local.to_vec()).await?;
        // `decode` has no rules for the wrapper around a bare byte string.
        let remote = Vec::<u8>::decode(&remote[..]).map_err(invalid)?;
        let remote: [u8; 32] = remote
            .try_into()
            .map_err(|_| invalid("ephemeral key must be 32 bytes"))?;

        let shared = secret.diffie_hellman(&EphemeralKey::from(remote));
        if !shared.was_contributory() {
            return Err(invalid("low order ephemeral key"));
        }
        let local_is_least = local < remote;
        let (low, high) = if local_is_least {
            (local, remote)
        } else {
            (remote, local)
        };

        let mut transcript =
            Transcript::new(b"TENDERMINT_SECRET_CONNECTION_TRANSCRIPT_HASH");
        transcript.append_message(b"EPHEMERAL_LOWER_PUBLIC_KEY", &low);
        transcript.append_message(b"EPHEMERAL_UPPER_PUBLIC_KEY", &high);
        transcript.append_message(b"DH_SECRET", shared.as_bytes());
        let mut challenge = [0; 32];
        transcript.challenge_bytes(b"SECRET_CONNECTION_MAC", &mut challenge);

        let mut keys = [0; 64];
        Hkdf::<Sha256>::new(None, shared.as_bytes())
            .expand(
                b"TENDERMINT_SECRET_CONNECTION_KEY_AND_CHALLENGE_GEN",
                &mut keys,
            )
            .map_err(|e| invalid(e.to_string()))?;
        let (first, second) = keys.split_at(32);
        let (recv, send) = if local_is_least {
            (first, second)
        } else {
            (second, first)
        };

        let mut conn = Self {
            inner,
            remote: PublicKey([0; 32]),
            recv: Cipher::new(recv),
            send: Cipher::new(send),
            frame: Box::new([0; SEALED_FRAME]),
            frame_len: 0,
            plain: 0..0,
            pending: Vec::new(),
            sent: 0,
        };
        let auth = AuthSigMessage {
            pub_key: Some((&key.public()).into()),
            sig: key.sign(&challenge).to_vec().into(),
        };
        let auth = exchange(&mut conn, &auth).await?;
        let auth: AuthSigMessage = decode(auth).map_err(invalid)?;
        let remote = auth.pub_key.ok_or_else(|| invalid("no public key"))?;
        conn.remote = remote.try_into()?;
        if !conn.remote.verify(&challenge, &auth.sig) {
            return Err(invalid("challenge verification failed"));
        }
        Ok(conn)
    }
}

/// Sends our message while reading the peer's, so that two peers writing at
/// once never wait for each other. Returns theirs, still encoded.
async fn exchange(
    stream: &mut (impl AsyncRead + AsyncWrite + Unpin),
    ours: &impl Message,
) -> Result<Vec<u8>> {
    let (mut r, mut w) = tokio::io::split(stream);
    let write = framing::write(&mut w, ours);
    let ((), (theirs, _)) =
        tokio::try_join!(write, framing::read_bytes(&mut r, MAX_HANDSHAKE_MSG))?;
    Ok(theirs)
}

impl<S> SecretConnection<S> {
    pub fn remote_public_key(&self) -> PublicKey {
        self.remote
    }

    pub fn get_ref(&self) -> &S {
        &self.inner
    }

    fn seal(&mut self, data: &[u8]) -> Result<()> {
        let nonce = self.send.next_nonce()?;
        let start = self.pending.len();
        self.pending
            .extend_from_slice(&(data.len() as u32).to_le_bytes());
        self.pending.extend_from_slice(data);
        self.pending.resize(start + FRAME, 0);
        let tag = self
            .send
            .aead
            .encrypt_in_place_detached(
                &nonce.into(),
                &[],
                &mut self.pending[start..],
            )
            .map_err(|_| invalid("could not encrypt a frame"))?;
        self.pending.extend_from_slice(&tag);
        Ok(())
    }

    fn open(&mut self) -> Result<()> {
        let nonce = self.recv.next_nonce()?;
        let (frame, tag) = self.frame.split_at_mut(FRAME);
        self.recv
            .aead
            .decrypt_in_place_detached(
                &nonce.into(),
                &[],
                frame,
                Tag::from_slice(tag),
            )
            .map_err(|_| invalid("could not decrypt a frame"))?;
        let len = u32::from_le_bytes([frame[0], frame[1], frame[2], frame[3]])
            as usize;
        if len > MAX_DATA {
            return Err(invalid("frame length is too large"));
        }
        self.plain = LEN_SIZE..LEN_SIZE + len;
        self.frame_len = 0;
        Ok(())
    }
}

impl<S: AsyncWrite + Unpin> SecretConnection<S> {
    fn poll_send(&mut self, cx: &mut Context<'_>) -> Poll<Result<()>> {
        while self.sent < self.pending.len() {
            let n = ready!(Pin::new(&mut self.inner)
                .poll_write(cx, &self.pending[self.sent..]))?;
            if n == 0 {
                return Poll::Ready(Err(ErrorKind::WriteZero.into()));
            }
            self.sent += n;
        }
        self.pending.clear();
        self.sent = 0;
        Poll::Ready(Ok(()))
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for SecretConnection<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        out: &mut ReadBuf<'_>,
    ) -> Poll<Result<()>> {
        let this = &mut *self;
        while this.plain.is_empty() {
            let mut buf = ReadBuf::new(&mut this.frame[this.frame_len..]);
            ready!(Pin::new(&mut this.inner).poll_read(cx, &mut buf))?;
            let n = buf.filled().len();
            if n == 0 {
                // Only an end between frames is a clean one.
                return Poll::Ready(match this.frame_len {
                    0 => Ok(()),
                    _ => Err(ErrorKind::UnexpectedEof.into()),
                });
            }
            this.frame_len += n;
            if this.frame_len == SEALED_FRAME {
                this.open()?;
            }
        }
        let n = this.plain.len().min(out.remaining());
        out.put_slice(&this.frame[this.plain.start..this.plain.start + n]);
        this.plain.start += n;
        Poll::Ready(Ok(()))
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for SecretConnection<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        data: &[u8],
    ) -> Poll<Result<usize>> {
        if self.pending.len() >= MAX_PENDING {
            ready!(self.poll_send(cx))?;
        }
        let room = (MAX_PENDING - self.pending.len()) / SEALED_FRAME * MAX_DATA;
        let n = data.len().min(room);
        for chunk in data[..n].chunks(MAX_DATA) {
            self.seal(chunk)?;
        }
        Poll::Ready(Ok(n))
    }

    fn poll_flush(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Result<()>> {
        ready!(self.poll_send(cx))?;
        Pin::new(&mut self.inner).poll_flush(cx)
    }

    fn poll_shutdown(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Result<()>> {
        ready!(self.poll_send(cx))?;
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

#[cfg(test)]
#[path = "secret_test.rs"]
mod tests;
