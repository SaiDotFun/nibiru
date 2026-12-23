use std::io::{self, BufReader, ErrorKind, Read, Write};
use std::net::TcpStream;
use std::os::unix::net::UnixStream;
use std::sync::{Mutex, PoisonError};

use nibiru_bft_types::proto::{abci::*, Message};
use nibiru_bft_types::Bytes;
use nibiru_node_abci::Application;
use nibiru_node_types::{Error, Result};

/// `maxMsgSize` in `bft/abci/types/messages.go`.
const MAX_MESSAGE: u64 = i32::MAX as u64;

/// An application in another process, over the ABCI socket protocol.
///
/// Like Go, it opens one connection each for consensus, the mempool, queries
/// and snapshots, so a slow query does not hold up a block. After an error a
/// connection refuses further calls, because replies could no longer be
/// matched to requests.
///
/// shortcut: one request at a time per connection. Send `CheckTx` requests
/// without waiting for each reply if the mempool needs more throughput.
pub struct SocketClient {
    consensus: Connection,
    mempool: Connection,
    query: Connection,
    snapshot: Connection,
}

trait Stream: Read + Write + Send {}
impl<T: Read + Write + Send> Stream for T {}

struct Connection(Mutex<Option<BufReader<Box<dyn Stream>>>>);

impl SocketClient {
    /// Connects to `tcp://host:port`, `unix://path`, or a bare `host:port`.
    pub fn connect(addr: &str) -> io::Result<Self> {
        Ok(Self {
            consensus: Connection::open(addr)?,
            mempool: Connection::open(addr)?,
            query: Connection::open(addr)?,
            snapshot: Connection::open(addr)?,
        })
    }
}

impl Connection {
    fn open(addr: &str) -> io::Result<Self> {
        let stream: Box<dyn Stream> = match addr
            .split_once("://")
            .unwrap_or(("tcp", addr))
        {
            ("tcp", target) => {
                let stream = TcpStream::connect(target)?;
                stream.set_nodelay(true)?;
                Box::new(stream)
            }
            ("unix", path) => Box::new(UnixStream::connect(path)?),
            _ => {
                let message = format!("unsupported ABCI address {addr:?}");
                return Err(io::Error::new(ErrorKind::InvalidInput, message));
            }
        };
        Ok(Self(Mutex::new(Some(BufReader::new(stream)))))
    }

    fn call(&self, request: request::Value) -> Result<response::Value> {
        // After a panic elsewhere the stream was taken, so this finds `None`.
        let mut slot = self.0.lock().unwrap_or_else(PoisonError::into_inner);
        let mut stream = slot
            .take()
            .ok_or_else(|| error("closed after an earlier error"))?;
        let response = exchange(&mut stream, request)?;
        *slot = Some(stream);
        Ok(response)
    }
}

/// The server holds replies back until it reads a flush request.
fn exchange(
    stream: &mut BufReader<Box<dyn Stream>>,
    request: request::Value,
) -> Result<response::Value> {
    let mut frames = Vec::new();
    for value in [request, request::Value::Flush(RequestFlush {})] {
        let request = Request { value: Some(value) };
        request
            .encode_length_delimited(&mut frames)
            .map_err(error)?;
    }
    stream.get_mut().write_all(&frames).map_err(lost)?;
    stream.get_mut().flush().map_err(lost)?;

    let response = read_response(stream)?;
    if let response::Value::Exception(e) = response {
        return Err(error(format!("application failed: {}", e.error)));
    }
    match read_response(stream)? {
        response::Value::Flush(_) => Ok(response),
        _ => Err(error("expected a flush reply")),
    }
}

fn read_response(reader: &mut impl Read) -> Result<response::Value> {
    let mut len = 0u64;
    for shift in (0..).step_by(7) {
        let mut byte = [0];
        reader.read_exact(&mut byte).map_err(lost)?;
        len |= u64::from(byte[0] & 0x7f) << shift;
        if len > MAX_MESSAGE || shift > 28 {
            return Err(error("message is too large"));
        }
        if byte[0] < 0x80 {
            break;
        }
    }
    // Grow the buffer as data arrives instead of trusting the length.
    let mut body = Vec::new();
    reader.take(len).read_to_end(&mut body).map_err(lost)?;
    if body.len() as u64 != len {
        return Err(error("connection closed inside a message"));
    }
    let response = Response::decode(Bytes::from(body)).map_err(error)?;
    response.value.ok_or_else(|| error("unknown response"))
}

fn lost(err: io::Error) -> Error {
    error(format!(
        "lost the connection to the application ({err}). Its own log may say \
         why. Start both again"
    ))
}

fn error(reason: impl ToString) -> Error {
    Error::Invalid(format!("ABCI client: {}", reason.to_string()))
}

/// Sends each method over its connection and expects the reply of that name.
macro_rules! forward {
    ($($connection:ident.$method:ident($kind:ident: $request:ty) -> $response:ty;)+) => {
        impl Application for SocketClient {
            $(fn $method(&self, request: $request) -> Result<$response> {
                match self.$connection.call(request::Value::$kind(request))? {
                    response::Value::$kind(response) => Ok(response),
                    _ => Err(error(concat!("wrong reply to ", stringify!($method)))),
                }
            })+
        }
    };
}

forward! {
    query.info(Info: RequestInfo) -> ResponseInfo;
    query.query(Query: RequestQuery) -> ResponseQuery;
    mempool.check_tx(CheckTx: RequestCheckTx) -> ResponseCheckTx;
    consensus.init_chain(InitChain: RequestInitChain) -> ResponseInitChain;
    consensus.prepare_proposal(PrepareProposal: RequestPrepareProposal)
        -> ResponsePrepareProposal;
    consensus.process_proposal(ProcessProposal: RequestProcessProposal)
        -> ResponseProcessProposal;
    consensus.extend_vote(ExtendVote: RequestExtendVote) -> ResponseExtendVote;
    consensus.verify_vote_extension(VerifyVoteExtension: RequestVerifyVoteExtension)
        -> ResponseVerifyVoteExtension;
    consensus.finalize_block(FinalizeBlock: RequestFinalizeBlock) -> ResponseFinalizeBlock;
    consensus.commit(Commit: RequestCommit) -> ResponseCommit;
    snapshot.list_snapshots(ListSnapshots: RequestListSnapshots) -> ResponseListSnapshots;
    snapshot.offer_snapshot(OfferSnapshot: RequestOfferSnapshot) -> ResponseOfferSnapshot;
    snapshot.load_snapshot_chunk(LoadSnapshotChunk: RequestLoadSnapshotChunk)
        -> ResponseLoadSnapshotChunk;
    snapshot.apply_snapshot_chunk(ApplySnapshotChunk: RequestApplySnapshotChunk)
        -> ResponseApplySnapshotChunk;
}

#[cfg(test)]
#[path = "client_test.rs"]
mod tests;
