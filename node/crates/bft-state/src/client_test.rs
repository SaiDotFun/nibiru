use std::sync::Arc;

use nibiru_bft_types::Bytes;
use nibiru_node_abci::Server;

use super::*;
use crate::testnode::{App, FailAt};

fn serve(addr: &str) -> (Arc<App>, SocketClient) {
    let app = Arc::new(App::default());
    let server = Server::bind(addr).unwrap();
    let addr = server
        .port()
        .map_or(addr.to_string(), |port| format!("127.0.0.1:{port}"));
    let served = app.clone();
    std::thread::spawn(move || server.serve(served));
    (app, SocketClient::connect(&addr).unwrap())
}

fn block(height: i64) -> RequestFinalizeBlock {
    let txs = vec![Bytes::from(vec![1; 300]), Bytes::new()];
    RequestFinalizeBlock {
        height,
        txs,
        hash: Bytes::from_static(b"hash"),
        ..Default::default()
    }
}

#[test]
fn runs_blocks_over_both_kinds_of_socket() {
    let dir = tempfile::tempdir().unwrap();
    let unix = format!("unix://{}", dir.path().join("app.sock").display());
    for addr in ["tcp://127.0.0.1:0", &unix] {
        let (app, client) = serve(addr);
        for height in 1..=20 {
            let results = client.finalize_block(block(height)).unwrap();
            assert_eq!(results.tx_results.len(), 2);
            client.commit(RequestCommit {}).unwrap();
            let info = client.info(RequestInfo::default()).unwrap();
            assert_eq!(
                (info.last_block_height, info.last_block_app_hash),
                (height, results.app_hash)
            );
        }
        assert_eq!(
            app.finalized.lock().unwrap()[4],
            block(5),
            "arrives unchanged"
        );
    }
}

#[test]
fn stays_closed_after_an_application_error() {
    let (app, client) = serve("tcp://127.0.0.1:0");
    *app.fail_at.lock().unwrap() = Some(FailAt::Finalize);
    let err = client.finalize_block(block(1)).unwrap_err().to_string();
    assert!(err.contains("planned failure"), "{err}");
    assert!(client.finalize_block(block(1)).is_err());
    // The other connections still work.
    client.info(RequestInfo::default()).unwrap();
}

#[test]
fn refuses_bad_replies() {
    let read = |bytes: &[u8]| read_response(&mut &bytes[..]);
    assert!(read(&[]).is_err());
    assert!(read(&[0xff; 6]).is_err(), "length over the limit");
    assert!(read(&[5, 1, 2]).is_err(), "cut off");
    assert!(read(&[0]).is_err(), "no value");
}

#[test]
fn says_what_to_do_when_the_application_is_gone() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("app.sock");
    let listener = std::os::unix::net::UnixListener::bind(&path).unwrap();
    let app =
        SocketClient::connect(&format!("unix://{}", path.display())).unwrap();
    drop(listener);
    let reason = app.info(Default::default()).unwrap_err().to_string();
    assert!(reason.contains("lost the connection"), "{reason}");
    assert!(reason.contains("Start both again"), "{reason}");
}

/// A Go application may answer with any bytes in a string.
#[test]
fn reads_an_answer_that_is_not_utf8() {
    let info = ResponseInfo {
        data: "a?b".into(),
        last_block_height: 7,
        ..Default::default()
    };
    let response = Response {
        value: Some(response::Value::Info(info)),
    };
    let mut bytes = response.encode_length_delimited_to_vec();
    let at = bytes.iter().position(|b| *b == b'?').unwrap();
    bytes[at] = 0xff;
    let answer = read_response(&mut &bytes[..]).unwrap();
    let response::Value::Info(info) = answer else {
        panic!("{answer:?}");
    };
    assert_eq!((&*info.data, info.last_block_height), ("a\u{fffd}b", 7));
}
