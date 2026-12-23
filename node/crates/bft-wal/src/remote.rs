use std::io;
use std::net::SocketAddr;
use std::os::unix::fs::FileTypeExt;
use std::sync::mpsc as sync;
use std::time::{Duration, Instant};

use nibiru_bft::Signer;
use nibiru_bft_crypto::{framing, PrivateKey, SecretConnection};
use nibiru_bft_types::proto::privval::message::Sum;
use nibiru_bft_types::proto::privval::*;
use nibiru_bft_types::{Proposal, PublicKey, Vote};
use tokio::io::{AsyncRead, AsyncWrite};
use tokio::sync::mpsc;
use tokio::time::{sleep, timeout};

use crate::{Error, Result};

const MAX_MESSAGE: usize = 10 * 1024;
/// For one request and its answer. A Go signer hangs up after as long without
/// a request, so an idle connection needs a ping before that.
const ANSWER_TIME: Duration = Duration::from_secs(5);
const PING_AFTER: Duration = Duration::from_secs(3);
const CONNECT_TIME: Duration = Duration::from_secs(3);
/// No new attempt starts later than this. A later vote is of no use.
const GIVE_UP: Duration = Duration::from_secs(5);
const RETRY_WAIT: Duration = Duration::from_millis(100);

/// Signs with a key in another process, which connects to us. Go's
/// `priv_validator_laddr`.
///
/// Anyone who can connect can take the signer's place and keep this node from
/// signing, so listen on a private address only.
pub struct RemoteSigner {
    chain_id: String,
    requests: mpsc::Sender<Request>,
    address: Option<SocketAddr>,
}

type Request = (Sum, sync::SyncSender<io::Result<Sum>>);

enum Listener {
    Tcp(std::net::TcpListener),
    Unix(std::os::unix::net::UnixListener),
}

trait Stream: AsyncRead + AsyncWrite + Unpin + Send {}
impl<S: AsyncRead + AsyncWrite + Unpin + Send> Stream for S {}

impl RemoteSigner {
    /// Listens on `tcp://host:port`, encrypted, or on `unix://path`.
    pub fn listen(address: &str, chain_id: &str) -> Result<Self> {
        let listener = match address.split_once("://") {
            Some(("unix", path)) => {
                // Left by an earlier run.
                if std::fs::symlink_metadata(path)
                    .is_ok_and(|m| m.file_type().is_socket())
                {
                    std::fs::remove_file(path)?;
                }
                let l = std::os::unix::net::UnixListener::bind(path)?;
                l.set_nonblocking(true)?;
                Listener::Unix(l)
            }
            Some(("tcp", address)) => bind_tcp(address)?,
            None => bind_tcp(address)?,
            Some((other, _)) => {
                let reason = format!("cannot listen on {other}");
                return Err(io::Error::other(reason).into());
            }
        };
        let address = match &listener {
            Listener::Tcp(l) => Some(l.local_addr()?),
            Listener::Unix(_) => None,
        };
        // At most one request is open, because every caller waits for it.
        let (requests, receiver) = mpsc::channel(1);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()?;
        std::thread::Builder::new()
            .name("remote-signer".into())
            .spawn(move || runtime.block_on(serve(listener, receiver)))?;
        Ok(Self {
            chain_id: chain_id.into(),
            requests,
            address,
        })
    }

    /// The address if it listens on TCP.
    pub fn address(&self) -> Option<SocketAddr> {
        self.address
    }

    fn request(&mut self, request: Sum) -> Result<Sum> {
        let start = Instant::now();
        loop {
            let (reply, answer) = sync::sync_channel(1);
            let stopped = || io::Error::other("remote signer thread stopped");
            self.requests
                .try_send((request.clone(), reply))
                .map_err(|_| stopped())?;
            match answer.recv().map_err(|_| stopped())? {
                Ok(answer) => return Ok(answer),
                Err(e) if start.elapsed() > GIVE_UP => return Err(e.into()),
                Err(_) => std::thread::sleep(RETRY_WAIT),
            }
        }
    }
}

impl Signer for RemoteSigner {
    fn public_key(&mut self) -> nibiru_bft::Result<PublicKey> {
        let chain_id = self.chain_id.clone();
        let request = Sum::PubKeyRequest(PubKeyRequest { chain_id });
        let Sum::PubKeyResponse(answer) = self.request(request)? else {
            return Err(unexpected().into());
        };
        accepted(answer.error)?;
        Ok(answer.pub_key.unwrap_or_default().try_into()?)
    }

    fn sign_vote(
        &mut self,
        chain_id: &str,
        vote: &mut Vote,
    ) -> nibiru_bft::Result<()> {
        let request = Sum::SignVoteRequest(SignVoteRequest {
            vote: Some((&*vote).into()),
            chain_id: chain_id.into(),
        });
        let Sum::SignedVoteResponse(answer) = self.request(request)? else {
            return Err(unexpected().into());
        };
        accepted(answer.error)?;
        let signed: Vote = answer.vote.unwrap_or_default().try_into()?;
        let expected = Vote {
            timestamp: signed.timestamp,
            signature: signed.signature.clone(),
            extension_signature: signed.extension_signature.clone(),
            ..vote.clone()
        };
        if signed != expected {
            return Err(unexpected().into());
        }
        *vote = signed;
        Ok(())
    }

    fn sign_proposal(
        &mut self,
        chain_id: &str,
        proposal: &mut Proposal,
    ) -> nibiru_bft::Result<()> {
        let request = Sum::SignProposalRequest(SignProposalRequest {
            proposal: Some((&*proposal).into()),
            chain_id: chain_id.into(),
        });
        let Sum::SignedProposalResponse(answer) = self.request(request)? else {
            return Err(unexpected().into());
        };
        accepted(answer.error)?;
        let signed: Proposal = answer.proposal.unwrap_or_default().try_into()?;
        let expected = Proposal {
            timestamp: signed.timestamp,
            signature: signed.signature.clone(),
            ..proposal.clone()
        };
        if signed != expected {
            return Err(unexpected().into());
        }
        *proposal = signed;
        Ok(())
    }
}

fn accepted(error: Option<RemoteSignerError>) -> Result<()> {
    match error {
        Some(e) => Err(Error::Refused(e.description)),
        None => Ok(()),
    }
}

fn unexpected() -> Error {
    Error::Refused("the remote signer answered something else".into())
}

fn bind_tcp(address: &str) -> io::Result<Listener> {
    let listener = std::net::TcpListener::bind(address)?;
    listener.set_nonblocking(true)?;
    Ok(Listener::Tcp(listener))
}

/// Runs until the [`RemoteSigner`] is dropped.
async fn serve(listener: Listener, mut requests: mpsc::Receiver<Request>) {
    let (sender, mut connections) = mpsc::channel(1);
    tokio::spawn(accept(listener, sender));
    let mut current: Option<Box<dyn Stream>> = None;
    loop {
        tokio::select! {
            request = requests.recv() => {
                let Some((request, reply)) = request else { return };
                if current.is_none() {
                    current = timeout(CONNECT_TIME, connections.recv())
                        .await
                        .unwrap_or(None);
                }
                // The caller always waits for this.
                let _ = reply.send(exchange(&mut current, request).await);
            }
            connection = connections.recv(), if current.is_none() => {
                current = connection;
            }
            () = sleep(PING_AFTER), if current.is_some() => {
                let ping = Sum::PingRequest(PingRequest {});
                // On failure the connection is gone and the signer dials again.
                let _ = exchange(&mut current, ping).await;
            }
        }
    }
}

/// Hangs up on any error. Otherwise a late answer could be taken for the
/// answer to the next request.
async fn exchange(
    current: &mut Option<Box<dyn Stream>>,
    request: Sum,
) -> io::Result<Sum> {
    let mut stream = current.take().ok_or(io::ErrorKind::NotConnected)?;
    let answer = timeout(ANSWER_TIME, async {
        let request = Message { sum: Some(request) };
        framing::write(&mut stream, &request).await?;
        framing::read::<Message>(&mut stream, MAX_MESSAGE).await
    });
    let (answer, _) = answer.await??;
    *current = Some(stream);
    answer.sum.ok_or_else(|| io::ErrorKind::InvalidData.into())
}

async fn accept(listener: Listener, to: mpsc::Sender<Box<dyn Stream>>) {
    let listener = match listener {
        Listener::Tcp(l) => {
            tokio::net::TcpListener::from_std(l).map(AsyncListener::Tcp)
        }
        Listener::Unix(l) => {
            tokio::net::UnixListener::from_std(l).map(AsyncListener::Unix)
        }
    };
    // shortcut: a new key at each start, store it once a signer checks it.
    let key = PrivateKey::generate();
    let Ok(listener) = listener else { return };
    loop {
        match listener.accept(&key).await {
            Ok(stream) => {
                if to.send(stream).await.is_err() {
                    return;
                }
            }
            Err(_) => sleep(RETRY_WAIT).await,
        }
    }
}

enum AsyncListener {
    Tcp(tokio::net::TcpListener),
    Unix(tokio::net::UnixListener),
}

impl AsyncListener {
    async fn accept(&self, key: &PrivateKey) -> io::Result<Box<dyn Stream>> {
        Ok(match self {
            Self::Tcp(l) => {
                let (stream, _) = l.accept().await?;
                let handshake = SecretConnection::handshake(stream, key);
                Box::new(timeout(ANSWER_TIME, handshake).await??)
            }
            Self::Unix(l) => Box::new(l.accept().await?.0),
        })
    }
}

#[cfg(test)]
#[path = "remote_test.rs"]
mod remote_test;
