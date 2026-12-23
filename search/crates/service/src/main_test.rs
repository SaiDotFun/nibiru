use std::io::{Read, Write};
use std::time::Instant;

use super::*;

/// The node cannot serve its newest block before the next one is committed. The
/// API adds that block again, see `Progress::latest`.
#[test]
fn the_reported_height_is_the_highest_one_the_node_can_serve() {
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    std::thread::spawn(move || {
        let body = r#"{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":"test-1","version":"0.38.0"},"sync_info":{"latest_block_height":"7"}}}"#;
        for stream in listener.incoming() {
            let mut stream = stream.unwrap();
            let _ = stream.read(&mut [0; 4096]);
            let length = body.len();
            let _ = write!(
                stream,
                "HTTP/1.1 200 OK\r\nconnection: close\r\ncontent-length: {length}\r\n\r\n{body}"
            );
        }
    });
    let progress = Arc::new(Progress::default());
    let seen = progress.clone();
    std::thread::spawn(move || {
        watch_height(&url, &seen, Duration::from_secs(2))
    });

    let deadline = Instant::now() + Duration::from_secs(5);
    while progress.latest.load(Ordering::Relaxed) != 6
        && Instant::now() < deadline
    {
        std::thread::sleep(Duration::from_millis(20));
    }
    assert_eq!(progress.latest.load(Ordering::Relaxed), 6);
}
