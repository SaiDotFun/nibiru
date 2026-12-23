use std::io::{Read, Write};
use std::net::TcpStream;

use axum::extract::ws::WebSocketUpgrade;
use axum::routing::get;
use tokio::task::{spawn_blocking, JoinHandle};

use super::*;

const SECOND: Duration = Duration::from_secs(1);

/// `/` answers at once, `/slow` after half a second, `/ws` echoes nothing.
async fn start(
    limits: Limits,
) -> (SocketAddr, oneshot::Sender<()>, JoinHandle<()>) {
    let slow = |request: Request| async {
        read_body(request).await.unwrap();
        sleep(SECOND / 2).await;
        "slow"
    };
    let quick = |request: Request| async {
        read_body(request).await.unwrap();
        "quick"
    };
    let socket = |upgrade: WebSocketUpgrade| async {
        upgrade.on_upgrade(|mut socket| async move {
            while let Some(Ok(_)) = socket.recv().await {}
        })
    };
    let router = Router::new()
        .route("/", get(quick))
        .route("/slow", get(slow))
        .route("/ws", get(socket));
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let (stop, stopped) = oneshot::channel();
    let server = tokio::spawn(serve_until(listener, router, limits, async {
        let _ = stopped.await;
    }));
    (address, stop, server)
}

struct Client(TcpStream);

impl Client {
    fn connect(address: SocketAddr) -> Self {
        let stream = TcpStream::connect(address).unwrap();
        stream.set_read_timeout(Some(SECOND * 20)).unwrap();
        Self(stream)
    }

    fn send(&mut self, text: &str) {
        self.0.write_all(text.as_bytes()).unwrap();
    }

    fn receive(&mut self, end: &str) -> String {
        let mut answer = Vec::new();
        while !answer.ends_with(end.as_bytes()) {
            let mut byte = [0];
            self.0.read_exact(&mut byte).unwrap();
            answer.push(byte[0]);
        }
        String::from_utf8(answer).unwrap()
    }

    /// Fails if the connection stays open.
    fn wait_for_end(&mut self) {
        match self.0.read(&mut [0]) {
            Ok(n) => assert_eq!(n, 0, "more data"),
            Err(e) => assert_eq!(e.kind(), io::ErrorKind::ConnectionReset),
        }
    }
}

const QUICK: &str = "GET / HTTP/1.1\r\nHost: node\r\n\r\n";

#[tokio::test]
async fn waits_longer_for_a_request_than_for_its_headers() {
    let limits = Limits {
        client_time: SECOND / 2,
        idle_time: SECOND * 3,
        ..Default::default()
    };
    let (address, _stop, _server) = start(limits).await;
    let client = spawn_blocking(move || {
        let mut client = Client::connect(address);
        client.send(QUICK);
        client.receive("quick");
        std::thread::sleep(SECOND);
        client.send(QUICK);
        client.receive("quick");

        // Headers that do not end.
        std::thread::sleep(SECOND);
        client.send("GET / HTTP/1.1\r\nHost:");
        let start = std::time::Instant::now();
        client.wait_for_end();
        assert!(start.elapsed() < SECOND * 2, "it had the idle time");

        // No request at all, on a connection in use and on a new one.
        let mut client = Client::connect(address);
        client.send(QUICK);
        client.receive("quick");
        let start = std::time::Instant::now();
        client.wait_for_end();
        assert!(start.elapsed() > SECOND * 2, "it had no idle time");
        let mut client = Client::connect(address);
        let start = std::time::Instant::now();
        client.wait_for_end();
        assert!(start.elapsed() < SECOND * 2, "it had the idle time");
    });
    client.await.unwrap();
}

/// A connection in each state: idle, with a running request, a WebSocket.
async fn connect(address: SocketAddr) -> [Client; 3] {
    let clients = spawn_blocking(move || {
        let mut idle = Client::connect(address);
        idle.send(QUICK);
        idle.receive("quick");
        let mut socket = Client::connect(address);
        socket.send(
            "GET /ws HTTP/1.1\r\nHost: node\r\nConnection: Upgrade\r\n\
             Upgrade: websocket\r\nSec-WebSocket-Version: 13\r\n\
             Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n",
        );
        assert!(socket.receive("\r\n\r\n").starts_with("HTTP/1.1 101"));
        let mut slow = Client::connect(address);
        slow.send(&QUICK.replace("/ ", "/slow "));
        std::thread::sleep(SECOND / 5);
        [idle, socket, slow]
    });
    clients.await.unwrap()
}

#[tokio::test]
async fn finishes_running_requests_and_closes_everything_on_a_stop() {
    let (address, stop, server) = start(Limits::default()).await;
    let [mut idle, mut socket, mut slow] = connect(address).await;
    stop.send(()).unwrap();
    // Well before `client_time`, since nothing is left to wait for.
    tokio::time::timeout(SECOND * 4, server).await.unwrap().unwrap();
    let clients = spawn_blocking(move || {
        slow.receive("slow");
        for client in [&mut idle, &mut socket, &mut slow] {
            client.wait_for_end();
        }
        assert!(TcpStream::connect(address).is_err());
    });
    clients.await.unwrap();
}

#[tokio::test]
async fn closes_everything_when_it_is_dropped() {
    let (address, _stop, server) = start(Limits::default()).await;
    let clients = connect(address).await;
    server.abort();
    let start = std::time::Instant::now();
    let ended = spawn_blocking(move || {
        for mut client in clients {
            client.wait_for_end();
        }
    });
    ended.await.unwrap();
    assert!(start.elapsed() < SECOND * 4);
}
