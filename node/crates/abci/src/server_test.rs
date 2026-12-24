use super::*;
use crate::abci::*;
use std::sync::mpsc::{channel, Receiver, Sender};
use std::sync::Mutex;

/// Blocks `finalize_block` until the test releases it, fails `commit`, and
/// panics on `init_chain`.
struct TestApp {
    started: Sender<()>,
    release: Mutex<Receiver<()>>,
}

impl Application for TestApp {
    fn info(&self, r: RequestInfo) -> Result<ResponseInfo> {
        Ok(ResponseInfo {
            data: r.version,
            ..Default::default()
        })
    }
    fn query(&self, r: RequestQuery) -> Result<ResponseQuery> {
        if r.path == "pruned" {
            return Err(Error::Pruned(7));
        }
        Ok(ResponseQuery {
            value: r.data,
            ..Default::default()
        })
    }
    fn check_tx(&self, r: RequestCheckTx) -> Result<ResponseCheckTx> {
        Ok(ResponseCheckTx {
            data: r.tx,
            ..Default::default()
        })
    }
    fn init_chain(&self, _: RequestInitChain) -> Result<ResponseInitChain> {
        panic!("init_chain")
    }
    fn finalize_block(
        &self,
        _: RequestFinalizeBlock,
    ) -> Result<ResponseFinalizeBlock> {
        self.started.send(()).unwrap();
        self.release.lock().unwrap().recv().unwrap();
        Ok(ResponseFinalizeBlock::default())
    }
    fn commit(&self, _: RequestCommit) -> Result<ResponseCommit> {
        Err(Error::Store("disk is full".into()))
    }
}

struct Fixture {
    addr: String,
    started: Receiver<()>,
    release: Sender<()>,
}

/// Serves on a free TCP port. The server thread lives until the test ends.
fn start() -> Fixture {
    let (started_tx, started) = channel();
    let (release, release_rx) = channel();
    let server = Server::bind("127.0.0.1:0").unwrap();
    let addr = format!("127.0.0.1:{}", server.port().unwrap());
    let app = TestApp {
        started: started_tx,
        release: Mutex::new(release_rx),
    };
    thread::spawn(move || server.serve(Arc::new(app)));
    Fixture {
        addr,
        started,
        release,
    }
}

fn frame(value: request::Value) -> Vec<u8> {
    Request { value: Some(value) }.encode_length_delimited_to_vec()
}

fn flush() -> Vec<u8> {
    frame(request::Value::Flush(RequestFlush {}))
}

fn check_tx(tx: String) -> Vec<u8> {
    frame(request::Value::CheckTx(RequestCheckTx {
        tx: tx.into(),
        r#type: 0,
    }))
}

/// Reads until the server closes or `count` responses arrive.
fn read(stream: &mut impl Read, count: usize) -> Vec<response::Value> {
    let mut reader = BufReader::new(stream);
    let mut out = vec![];
    while out.len() < count && !reader.fill_buf().unwrap().is_empty() {
        let mut len = 0usize;
        for shift in (0..).step_by(7) {
            let mut byte = [0];
            reader.read_exact(&mut byte).unwrap();
            len |= usize::from(byte[0] & 0x7f) << shift;
            if byte[0] < 0x80 {
                break;
            }
        }
        let mut body = vec![0; len];
        reader.read_exact(&mut body).unwrap();
        out.push(Response::decode(&body[..]).unwrap().value.unwrap());
    }
    out
}

fn exception(values: &[response::Value]) -> &str {
    match values.last() {
        Some(response::Value::Exception(e)) => &e.error,
        other => panic!("expected an exception, got {other:?}"),
    }
}

#[test]
fn pipelined_requests_are_answered_in_order() {
    let mut stream = TcpStream::connect(start().addr).unwrap();
    let mut sent: Vec<u8> =
        (0..1000).flat_map(|i| check_tx(format!("tx{i}"))).collect();
    sent.extend(flush());
    // Split writes in odd places so that frames arrive in pieces.
    for part in sent.chunks(777) {
        stream.write_all(part).unwrap();
    }
    let got = read(&mut stream, 1001);
    for (i, value) in got[..1000].iter().enumerate() {
        let response::Value::CheckTx(r) = value else {
            panic!("{value:?}")
        };
        assert_eq!(r.data, format!("tx{i}"));
    }
    assert!(matches!(got[1000], response::Value::Flush(_)));
}

#[test]
fn responses_wait_for_flush() {
    let mut stream = TcpStream::connect(start().addr).unwrap();
    stream.write_all(&check_tx("a".into())).unwrap();
    stream
        .set_read_timeout(Some(Duration::from_millis(200)))
        .unwrap();
    let err = stream.read(&mut [0]).unwrap_err();
    assert!(matches!(
        err.kind(),
        ErrorKind::WouldBlock | ErrorKind::TimedOut
    ));
    stream.write_all(&flush()).unwrap();
    assert_eq!(read(&mut stream, 2).len(), 2);
}

#[test]
fn a_running_block_does_not_delay_other_connections() {
    let server = start();
    let mut consensus = TcpStream::connect(&server.addr).unwrap();
    consensus
        .write_all(&frame(request::Value::FinalizeBlock(Default::default())))
        .unwrap();
    consensus.write_all(&flush()).unwrap();
    server.started.recv().unwrap();

    let mut others: Vec<_> = (0..3)
        .map(|_| TcpStream::connect(&server.addr).unwrap())
        .collect();
    for stream in &mut others {
        stream
            .write_all(&frame(request::Value::Query(Default::default())))
            .unwrap();
        stream.write_all(&flush()).unwrap();
        assert_eq!(read(stream, 2).len(), 2);
    }
    server.release.send(()).unwrap();
    assert!(matches!(
        read(&mut consensus, 2)[0],
        response::Value::FinalizeBlock(_)
    ));
}

#[test]
fn an_application_error_reaches_the_client() {
    let mut stream = TcpStream::connect(start().addr).unwrap();
    stream
        .write_all(&frame(request::Value::Commit(RequestCommit {})))
        .unwrap();
    // Unread input must not cost the client the exception.
    stream.write_all(&check_tx("x".repeat(100_000))).unwrap();
    assert_eq!(exception(&read(&mut stream, 1)), "store: disk is full");
}

#[test]
fn a_bad_query_gets_an_error_code() {
    let mut stream = TcpStream::connect(start().addr).unwrap();
    // Go strings may hold any bytes. This path is the single byte 0xff.
    stream.write_all(&[5, QUERY_TAG, 3, 0x12, 1, 0xff]).unwrap();
    let query = |path: &str| {
        frame(request::Value::Query(RequestQuery {
            path: path.into(),
            ..Default::default()
        }))
    };
    stream.write_all(&query("pruned")).unwrap();
    stream.write_all(&query("good")).unwrap();
    stream.write_all(&flush()).unwrap();
    let got = read(&mut stream, 4);
    for (value, code, log) in [
        (&got[0], 1, "not UTF-8"),
        (&got[1], 1, "height 7 is outside retained history"),
        (&got[2], 0, ""),
    ] {
        let response::Value::Query(r) = value else {
            panic!("{value:?}")
        };
        assert_eq!(r.code, code);
        assert!(r.log.contains(log), "{}", r.log);
    }
}

#[test]
fn a_panic_closes_only_its_own_connection() {
    let server = start();
    let mut broken = TcpStream::connect(&server.addr).unwrap();
    broken
        .write_all(&frame(request::Value::InitChain(Default::default())))
        .unwrap();
    assert_eq!(broken.read(&mut [0]).unwrap(), 0);
    let mut stream = TcpStream::connect(&server.addr).unwrap();
    stream.write_all(&flush()).unwrap();
    assert_eq!(read(&mut stream, 1).len(), 1);
}

#[test]
fn malformed_input_is_refused() {
    let (started, _started) = channel();
    let (_release, release) = channel();
    let app = TestApp {
        started,
        release: Mutex::new(release),
    };
    let serve = |mut input: &[u8]| {
        let mut out = vec![];
        let result = serve_connection(&app, &mut input, &mut out);
        (result, read(&mut &out[..], usize::MAX))
    };
    for (input, want) in [
        (&[0xff, 0xff, 0xff, 0xff, 0x0f][..], "too large"),
        (&[0x80, 0x80, 0x80, 0x80, 0x80, 0x80][..], "too large"),
        (&[0x05, 0x01][..], "unexpected end of file"),
        (&[0x80][..], "failed to fill whole buffer"),
        (&[0x02, 0xff, 0xff][..], "ABCI request"),
        (&[0x00][..], "unknown ABCI request"),
        // Field 4 was SetOption, which ABCI 2.0 removed.
        (&[0x02, 0x22, 0x00][..], "unknown ABCI request"),
    ] {
        let (result, sent) = serve(input);
        assert!(result.is_err(), "{input:x?}");
        assert!(
            exception(&sent).contains(want),
            "{input:x?}: {}",
            exception(&sent)
        );
    }
    assert!(
        serve(&[]).0.is_ok(),
        "closing between messages is not an error"
    );
}

#[test]
fn unix_socket_is_reused_only_when_stale() {
    let path = std::env::temp_dir()
        .join(format!("nibiru-abci-{}.sock", std::process::id()));
    let addr = format!("unix://{}", path.display());
    let _ = fs::remove_file(&path);

    let live = Server::bind(&addr).unwrap();
    assert!(
        Server::bind(&addr).is_err(),
        "a live server keeps its socket"
    );
    drop(live);
    assert!(path.exists(), "a dead server leaves its file behind");
    Server::bind(&addr).unwrap();

    fs::remove_file(&path).unwrap();
    fs::write(&path, "data").unwrap();
    assert!(Server::bind(&addr).is_err());
    assert_eq!(
        fs::read(&path).unwrap(),
        b"data",
        "never delete a regular file"
    );
    fs::remove_file(&path).unwrap();

    assert!(Server::bind("http://127.0.0.1:0").is_err());
}

#[test]
fn default_proposal_respects_the_size_limit() {
    let app = TestApp {
        started: channel().0,
        release: Mutex::new(channel().1),
    };
    let propose = |max_tx_bytes| {
        let txs = vec![
            Bytes::from(vec![1; 98]),
            Bytes::from(vec![2; 200]),
            Bytes::new(),
        ];
        let request = RequestPrepareProposal {
            max_tx_bytes,
            txs,
            ..Default::default()
        };
        app.prepare_proposal(request).unwrap().txs.len()
    };
    // Encoded sizes: 100, 203 and 2 bytes.
    assert_eq!([99, 100, 302, 303, 305].map(propose), [0, 1, 1, 2, 3]);
}
