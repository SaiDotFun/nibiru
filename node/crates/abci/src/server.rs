use crate::abci::{
    request, response, Request, Response, ResponseEcho, ResponseException,
    ResponseFlush, ResponseQuery,
};
use crate::Application;
use bytes::Bytes;
use nibiru_node_types::{Error, Result};
use prost::Message;
use std::io::{self, BufRead, BufReader, BufWriter, ErrorKind, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::os::unix::fs::FileTypeExt;
use std::os::unix::net::{UnixListener, UnixStream};
use std::sync::Arc;
use std::time::Duration;
use std::{fs, thread};

/// The largest message the Go side accepts (`maxMsgSize`).
const MAX_MESSAGE: u64 = i32::MAX as u64;

/// How an encoded [`Request`] that holds a query starts: field 6, with a length.
const QUERY_TAG: u8 = 6 << 3 | 2;

/// Serves an [`Application`] over the CometBFT socket protocol.
///
/// The protocol has no authentication, so listen on a Unix socket or a
/// loopback address.
pub struct Server {
    listener: Listener,
}

enum Listener {
    Tcp(TcpListener),
    Unix(UnixListener),
}

impl Server {
    /// Binds `tcp://host:port`, `unix://path`, or a bare `host:port`, the
    /// forms that `proxy_app` accepts.
    pub fn bind(addr: &str) -> io::Result<Self> {
        let (protocol, target) = addr.split_once("://").unwrap_or(("tcp", addr));
        let listener = match protocol {
            "tcp" => Listener::Tcp(TcpListener::bind(target)?),
            "unix" => {
                remove_stale_socket(target)?;
                Listener::Unix(UnixListener::bind(target)?)
            }
            _ => {
                let message = format!("unsupported ABCI address {addr:?}");
                return Err(io::Error::new(ErrorKind::InvalidInput, message));
            }
        };
        Ok(Self { listener })
    }

    /// The bound TCP port, or `None` for a Unix socket.
    pub fn port(&self) -> Option<u16> {
        match &self.listener {
            Listener::Tcp(listener) => {
                listener.local_addr().ok().map(|addr| addr.port())
            }
            Listener::Unix(_) => None,
        }
    }

    /// Accepts connections until the process ends, one thread for each.
    pub fn serve(self, app: Arc<dyn Application>) -> ! {
        loop {
            let app = app.clone();
            let accepted = match &self.listener {
                Listener::Tcp(listener) => {
                    listener.accept().and_then(|(stream, _)| {
                        // Every reply is awaited, so never hold one back to batch it.
                        stream.set_nodelay(true)?;
                        spawn(move || run(&*app, &stream as &TcpStream, &stream))
                    })
                }
                Listener::Unix(listener) => {
                    listener.accept().and_then(|(stream, _)| {
                        spawn(move || {
                            run(&*app, &stream as &UnixStream, &stream)
                        })
                    })
                }
            };
            if let Err(err) = accepted {
                eprintln!("abci: accept failed: {err}");
                thread::sleep(Duration::from_millis(100));
            }
        }
    }
}

fn spawn(connection: impl FnOnce() + Send + 'static) -> io::Result<()> {
    thread::Builder::new()
        .name("abci".into())
        .spawn(connection)
        .map(drop)
}

/// A process that was killed leaves its socket file behind, and binding to an
/// existing file fails. Remove it only when nothing is listening.
fn remove_stale_socket(path: &str) -> io::Result<()> {
    let is_socket = fs::symlink_metadata(path)
        .is_ok_and(|meta| meta.file_type().is_socket());
    if !is_socket {
        return Ok(());
    }
    match UnixStream::connect(path) {
        Err(err) if err.kind() == ErrorKind::ConnectionRefused => {
            fs::remove_file(path)
        }
        _ => Ok(()),
    }
}

fn run(app: &dyn Application, reader: impl Read, writer: impl Write) {
    let mut reader = BufReader::new(reader);
    let Err(err) = serve_connection(app, &mut reader, writer) else {
        return;
    };
    eprintln!("abci: connection failed: {err}");
    // Closing a socket with unread input can discard the exception before the
    // client reads it, so wait for the client to close first.
    let _ = io::copy(&mut reader, &mut io::sink());
}

/// Answers requests in order until the client closes the connection. An error
/// is sent to the client as an exception, which makes consensus stop.
fn serve_connection(
    app: &dyn Application,
    reader: &mut impl BufRead,
    writer: impl Write,
) -> Result<()> {
    let mut writer = BufWriter::new(writer);
    loop {
        let answered = match read_message(reader) {
            Ok(None) => return Ok(()),
            Ok(Some(body)) => answer(app, body),
            Err(err) => Err(err),
        };
        let (value, failure) = match answered {
            Ok(value) => (value, None),
            Err(err) => {
                let error = err.to_string();
                (
                    response::Value::Exception(ResponseException { error }),
                    Some(err),
                )
            }
        };
        let flush =
            failure.is_some() || matches!(value, response::Value::Flush(_));
        let frame =
            Response { value: Some(value) }.encode_length_delimited_to_vec();
        writer.write_all(&frame).map_err(io_error)?;
        if flush {
            writer.flush().map_err(io_error)?;
        }
        if let Some(err) = failure {
            return Err(err);
        }
    }
}

fn io_error(err: io::Error) -> Error {
    Error::Invalid(format!("ABCI connection: {err}"))
}

/// Reads one message prefixed by its varint length. `None` means the client
/// closed the connection between messages.
fn read_message(reader: &mut impl BufRead) -> Result<Option<Bytes>> {
    if reader.fill_buf().map_err(io_error)?.is_empty() {
        return Ok(None);
    }
    let mut len = 0u64;
    for shift in (0..).step_by(7) {
        let mut byte = [0];
        reader.read_exact(&mut byte).map_err(io_error)?;
        len |= u64::from(byte[0] & 0x7f) << shift;
        if len > MAX_MESSAGE || shift > 28 {
            return Err(Error::Invalid("ABCI message is too large".into()));
        }
        if byte[0] < 0x80 {
            break;
        }
    }
    // Grow the buffer as data arrives instead of trusting the length.
    let mut body = Vec::new();
    reader.take(len).read_to_end(&mut body).map_err(io_error)?;
    if body.len() as u64 != len {
        return Err(io_error(ErrorKind::UnexpectedEof.into()));
    }
    Ok(Some(Bytes::from(body)))
}

fn answer(app: &dyn Application, body: Bytes) -> Result<response::Value> {
    let is_query = body.first() == Some(&QUERY_TAG);
    let answered = Request::decode(body)
        .map_err(|err| Error::Invalid(format!("ABCI request: {err}")))
        .and_then(|request| handle(app, request));
    match answered {
        // RPC users write the queries, so a bad one gets an error code, the one
        // the Cosmos SDK uses for an unregistered error.
        Err(err) if is_query => Ok(response::Value::Query(ResponseQuery {
            code: 1,
            codespace: "undefined".into(),
            log: err.to_string(),
            ..Default::default()
        })),
        answered => answered,
    }
}

fn handle(app: &dyn Application, request: Request) -> Result<response::Value> {
    use request::Value as Req;
    use response::Value as Res;
    let Some(value) = request.value else {
        return Err(Error::Invalid("unknown ABCI request".into()));
    };
    Ok(match value {
        Req::Echo(r) => Res::Echo(ResponseEcho { message: r.message }),
        Req::Flush(_) => Res::Flush(ResponseFlush {}),
        Req::Info(r) => Res::Info(app.info(r)?),
        Req::Query(r) => Res::Query(app.query(r)?),
        Req::CheckTx(r) => Res::CheckTx(app.check_tx(r)?),
        Req::InitChain(r) => Res::InitChain(app.init_chain(r)?),
        Req::PrepareProposal(r) => {
            Res::PrepareProposal(app.prepare_proposal(r)?)
        }
        Req::ProcessProposal(r) => {
            Res::ProcessProposal(app.process_proposal(r)?)
        }
        Req::ExtendVote(r) => Res::ExtendVote(app.extend_vote(r)?),
        Req::VerifyVoteExtension(r) => {
            Res::VerifyVoteExtension(app.verify_vote_extension(r)?)
        }
        Req::FinalizeBlock(r) => Res::FinalizeBlock(app.finalize_block(r)?),
        Req::Commit(r) => Res::Commit(app.commit(r)?),
        Req::ListSnapshots(r) => Res::ListSnapshots(app.list_snapshots(r)?),
        Req::OfferSnapshot(r) => Res::OfferSnapshot(app.offer_snapshot(r)?),
        Req::LoadSnapshotChunk(r) => {
            Res::LoadSnapshotChunk(app.load_snapshot_chunk(r)?)
        }
        Req::ApplySnapshotChunk(r) => {
            Res::ApplySnapshotChunk(app.apply_snapshot_chunk(r)?)
        }
    })
}

#[cfg(test)]
#[path = "server_test.rs"]
mod tests;
