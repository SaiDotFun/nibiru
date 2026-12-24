//! What happens when clients are slow or too many. The backend answers from the
//! recording, and stops while a test holds its lock.

use std::io::{Read, Write};
use std::net::TcpStream;
use std::sync::Arc;
use std::time::Duration;

use nibiru_node_rpc::transport::Limits;

use crate::{serve_rest, Service};
use crate::go_test::{ask, recorded, start, Case, Servers, Tape};

const POOL: &str = "/cosmos/staking/v1beta1/pool";

async fn one_place(limits: Limits, grpc_connections: usize) -> (Arc<Tape>, Servers) {
    let (_, tape, version) = recorded();
    let timeout = Duration::from_millis(500);
    let servers = start(tape.clone(), version, 1, timeout, limits, grpc_connections).await;
    (tape, servers)
}

async fn get(servers: &Servers) -> (i32, String) {
    let case = Case { path: POOL.into(), ..Default::default() };
    let answer = ask(servers, &case).await;
    (answer.code, answer.body)
}

#[tokio::test(flavor = "multi_thread")]
async fn refuses_more_work_than_allowed() {
    let (tape, servers) = one_place(Limits::default(), 9).await;
    let (sender, stop) = std::sync::mpsc::channel::<()>();
    let (held, is_held) = std::sync::mpsc::channel();
    let other = tape.clone();
    let holder = std::thread::spawn(move || {
        let _lock = other.seen.lock().unwrap();
        held.send(()).unwrap();
        let _ = stop.recv();
    });
    is_held.recv().unwrap();

    assert_eq!(get(&servers).await.0, 504, "the backend does not answer");
    // It still runs, so it keeps its place.
    let (code, body) = get(&servers).await;
    assert_eq!(code, 429, "{body}");

    drop(sender);
    holder.join().unwrap();
    tokio::time::sleep(Duration::from_millis(200)).await;
    assert_eq!(get(&servers).await.0, 200);
}

#[tokio::test(flavor = "multi_thread")]
async fn a_slow_body_holds_no_place() {
    let limits = Limits {
        client_time: Duration::from_secs(1),
        body_bytes: 100,
        ..Default::default()
    };
    let (_, servers) = one_place(limits, 9).await;
    let post = |length: usize| {
        let mut stream = TcpStream::connect(&servers.rest).unwrap();
        let head = "POST /cosmos/tx/v1beta1/simulate HTTP/1.0\r\nContent-Length:";
        write!(stream, "{head} {length}\r\n\r\n").unwrap();
        stream
    };
    let mut slow = post(50);
    assert_eq!(get(&servers).await.0, 200);

    let answer = tokio::task::spawn_blocking(move || {
        let mut answer = String::new();
        slow.read_to_string(&mut answer).unwrap();
        answer
    });
    let answer = answer.await.unwrap();
    assert!(answer.starts_with("HTTP/1.0 400"), "{answer}");

    let mut large = post(101);
    let answer = tokio::task::spawn_blocking(move || {
        let _ = large.write_all(&[b' '; 101]);
        let mut answer = String::new();
        let _ = large.read_to_string(&mut answer);
        answer
    });
    let answer = answer.await.unwrap();
    assert!(answer.contains("request body too large"), "{answer}");
}

#[tokio::test(flavor = "multi_thread")]
async fn grpc_connections_wait_for_a_place() {
    let (_, servers) = one_place(Limits::default(), 1).await;
    let idle = TcpStream::connect(&servers.grpc).unwrap();
    tokio::time::sleep(Duration::from_millis(200)).await;
    let case = Case {
        path: "/cosmos.staking.v1beta1.Query/Pool".into(),
        request: Some(String::new()),
        ..Default::default()
    };
    let wait = Duration::from_millis(500);
    assert!(tokio::time::timeout(wait, ask(&servers, &case)).await.is_err());
    drop(idle);
    let answer = tokio::time::timeout(wait * 10, ask(&servers, &case)).await;
    assert_eq!(answer.unwrap().code, 0);
}

#[tokio::test(flavor = "multi_thread")]
async fn cors_and_stop() {
    let (_, tape, version) = recorded();
    let service = Service::new(tape, version, 9, Duration::from_secs(5));
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let stopped = async { drop(stopped.await) };
    let server = tokio::spawn(serve_rest(service, listener, Limits::default(), true, stopped));

    let answer = tokio::task::spawn_blocking(move || {
        let mut stream = TcpStream::connect(address).unwrap();
        let request = format!("GET {POOL} HTTP/1.0\r\nOrigin: https://a.example\r\n\r\n");
        stream.write_all(request.as_bytes()).unwrap();
        let mut answer = String::new();
        stream.read_to_string(&mut answer).unwrap();
        answer
    });
    let answer = answer.await.unwrap().to_lowercase();
    assert!(answer.contains("access-control-allow-origin: *"), "{answer}");

    let mut idle = TcpStream::connect(address).unwrap();
    tokio::time::sleep(Duration::from_millis(100)).await;
    stop.send(()).unwrap();
    tokio::time::timeout(Duration::from_secs(5), server).await.unwrap().unwrap();
    assert!(TcpStream::connect(address).is_err());
    let closed = tokio::task::spawn_blocking(move || idle.read(&mut [0; 1]));
    assert!(matches!(closed.await.unwrap(), Ok(0) | Err(_)), "still open");
}
