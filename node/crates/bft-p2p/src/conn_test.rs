use super::*;
use tokio::io::{duplex, split, AsyncReadExt, DuplexStream};
use tokio::sync::mpsc::{unbounded_channel, UnboundedReceiver};
use tokio::task::JoinHandle;

type Received = UnboundedReceiver<(u8, Bytes)>;

fn unlimited() -> ConnConfig {
    ConnConfig {
        send_rate: 0,
        recv_rate: 0,
        ..Default::default()
    }
}

fn start(
    stream: DuplexStream,
    descs: &[ChannelDescriptor],
    config: ConnConfig,
) -> (Conn, Received, JoinHandle<Result<(), Error>>) {
    let (conn, driver) = Conn::new(descs, config);
    let (tx, rx) = unbounded_channel();
    let (r, w) = split(stream);
    let run = driver.run(r, w, move |ch, msg| {
        let _ = tx.send((ch, msg));
        std::future::ready(Ok(()))
    });
    (conn, rx, tokio::spawn(run))
}

fn frame(sum: Option<Sum>) -> Vec<u8> {
    Packet { sum }.encode_length_delimited_to_vec()
}

fn data(channel_id: i32, eof: bool, len: usize) -> Vec<u8> {
    frame(Some(Sum::PacketMsg(PacketMsg {
        channel_id,
        eof,
        data: vec![1; len].into(),
    })))
}

#[tokio::test(start_paused = true)]
async fn carries_messages_of_any_size() {
    let descs = [ChannelDescriptor::new(1, 1), ChannelDescriptor::new(2, 5)];
    let (a, b) = duplex(4096);
    let (a, _rx, _run) = start(a, &descs, unlimited());
    let (_b, mut rx, _run) = start(b, &descs, unlimited());
    for len in [0, 1, 1023, 1024, 1025, 2048, 1 << 20] {
        let msg = Bytes::from(vec![len as u8; len]);
        assert!(a.send(2, msg.clone()).await);
        assert_eq!(rx.recv().await.unwrap(), (2, msg));
    }
    assert!(!a.try_send(9, Bytes::new()));
}

#[tokio::test(start_paused = true)]
async fn shares_the_connection_by_priority() {
    let mut descs = [ChannelDescriptor::new(1, 1), ChannelDescriptor::new(2, 4)];
    descs.iter_mut().for_each(|d| d.send_queue = 1000);
    let (a, mut b) = duplex(1 << 22);
    let (a, _rx, _run) = start(a, &descs, unlimited());
    for _ in 0..1000 {
        assert!(
            a.try_send(1, vec![0; 1024].into())
                && a.try_send(2, vec![0; 1024].into())
        );
    }
    let mut count = [0; 3];
    for _ in 0..500 {
        let (packet, _) = framing::read::<Packet>(&mut b, 2000).await.unwrap();
        let Some(Sum::PacketMsg(msg)) = packet.sum else {
            panic!()
        };
        count[msg.channel_id as usize] += 1;
    }
    assert!((95..=105).contains(&count[1]), "{count:?}");
}

#[tokio::test(start_paused = true)]
async fn full_queue_refuses_then_times_out() {
    // Nobody reads the other end, so the pipe and then the queue fill up.
    let (a, _b) = duplex(10);
    let (a, _rx, _run) = start(a, &[ChannelDescriptor::new(1, 1)], unlimited());
    assert!(a.can_send(1));
    let big = Bytes::from(vec![0; 1 << 20]);
    assert!(a.send(1, big.clone()).await);
    assert!(a.send(1, big.clone()).await);
    assert!(!a.can_send(1));
    assert!(!a.try_send(1, big.clone()));
    let start = Instant::now();
    assert!(!a.send(1, big).await);
    assert_eq!(start.elapsed().as_secs(), 10);
    assert_eq!(a.status().channels[0].queue_size, 2);
}

#[tokio::test(start_paused = true)]
async fn answers_pings_and_needs_pongs() {
    let (a, mut b) = duplex(4096);
    let (_a, _rx, run) = start(a, &[ChannelDescriptor::new(1, 1)], unlimited());
    let ping = frame(Some(Sum::PacketPing(PacketPing {})));
    let pong = frame(Some(Sum::PacketPong(PacketPong {})));
    b.write_all(&ping).await.unwrap();
    let mut got = vec![0; pong.len()];
    b.read_exact(&mut got).await.unwrap();
    assert_eq!(got, pong);

    let begin = Instant::now();
    b.read_exact(&mut got).await.unwrap();
    assert_eq!(got, ping);
    assert_eq!(begin.elapsed().as_secs(), 60);
    b.write_all(&pong).await.unwrap();
    // The first ping was answered; the second, at 120 s, is not.
    assert!(matches!(run.await.unwrap(), Err(Error::Timeout("pong"))));
    assert_eq!(begin.elapsed().as_secs(), 165);
}

#[tokio::test(start_paused = true)]
async fn drain_sends_everything_first() {
    let mut desc = ChannelDescriptor::new(1, 1);
    desc.send_queue = 50;
    let (a, b) = duplex(2000);
    let (a, _rx, run_a) = start(a, std::slice::from_ref(&desc), unlimited());
    let (b, mut rx, run_b) = start(b, &[desc], unlimited());
    for i in 0..50u8 {
        assert!(a.try_send(1, vec![i; 3000].into()));
    }
    a.drain();
    assert!(!a.try_send(1, Bytes::new()));
    run_a.await.unwrap().unwrap();
    assert!(matches!(run_b.await.unwrap(), Err(Error::Closed)));
    b.closed().await;
    for i in 0..50u8 {
        assert_eq!(rx.recv().await.unwrap().1, vec![i; 3000]);
    }
}

/// What a hostile or broken peer can put on the wire ends the connection.
#[tokio::test(start_paused = true)]
async fn rejects_bad_packets() {
    let mut desc = ChannelDescriptor::new(1, 1);
    desc.max_message = 1500;
    let cases: [(&str, Vec<u8>, &str); 7] = [
        ("unknown channel", data(2, true, 1), "unknown channel"),
        ("negative channel", data(-1, true, 1), "unknown channel"),
        ("channel wraps to 1", data(257, true, 1), "unknown channel"),
        ("empty packet", frame(None), "unknown packet"),
        ("large packet", data(1, true, 1025), "exceeds max size"),
        (
            "large message",
            [data(1, false, 1000), data(1, true, 501)].concat(),
            "exceeds 1500",
        ),
        ("garbage", vec![3, 0xff, 0xff, 0xff], "protocol"),
    ];
    for (name, wire, want) in cases {
        let (a, mut b) = duplex(1 << 16);
        let (_a, _rx, run) = start(a, std::slice::from_ref(&desc), unlimited());
        b.write_all(&wire).await.unwrap();
        let err = run.await.unwrap().unwrap_err().to_string();
        assert!(err.contains(want), "{name}: {err}");
    }
    // Exactly at both limits is fine.
    let (a, mut b) = duplex(1 << 16);
    let (_a, mut rx, _run) = start(a, &[desc], unlimited());
    b.write_all(&[data(1, false, 1024), data(1, true, 476)].concat())
        .await
        .unwrap();
    assert_eq!(rx.recv().await.unwrap().1.len(), 1500);
}

#[tokio::test(start_paused = true)]
async fn a_panicking_handler_only_ends_the_connection() {
    let (a, mut b) = duplex(4096);
    let (_conn, driver) =
        Conn::new(&[ChannelDescriptor::new(1, 1)], unlimited());
    let (r, w) = split(a);
    b.write_all(&data(1, true, 1)).await.unwrap();
    async fn fail() -> Result<(), Error> {
        panic!("on purpose")
    }
    assert!(driver.run(r, w, |_, _| fail()).await.is_err());
}

/// A peer that only sends pings and never reads cannot make us buffer pongs.
#[tokio::test(start_paused = true)]
async fn ping_flood_without_reading_ends_the_connection() {
    let (a, b) = duplex(64);
    let (_a, _rx, run) = start(a, &[ChannelDescriptor::new(1, 1)], unlimited());
    let (_unread, mut w) = split(b);
    let ping = frame(Some(Sum::PacketPing(PacketPing {})));
    let flood = tokio::spawn(async move {
        let mut sent = 0u64;
        while w.write_all(&ping).await.is_ok() {
            sent += 1;
            tokio::time::sleep(Duration::from_millis(1)).await;
        }
        sent
    });
    let begin = Instant::now();
    assert!(matches!(run.await.unwrap(), Err(Error::Timeout("write"))));
    assert_eq!(begin.elapsed().as_secs(), 45);
    // It kept reading all along: only the unread pongs were stuck.
    assert!(flood.await.unwrap() > 40_000);
}

#[tokio::test(start_paused = true)]
async fn holds_a_flood_to_the_receive_rate() {
    let config = ConnConfig {
        recv_rate: 100_000,
        ..unlimited()
    };
    let (a, mut b) = duplex(4096);
    let (a, _rx, _run) = start(a, &[ChannelDescriptor::new(1, 1)], config);
    let packet = data(1, true, 1024);
    let begin = Instant::now();
    while begin.elapsed() < Duration::from_secs(10) {
        b.write_all(&packet).await.unwrap();
    }
    let got = a.status().recv.bytes;
    // One packet over in each of the 100 samples.
    assert!((900_000..1_110_000).contains(&got), "{got}");
}

/// While a reactor is busy with one message, nothing more is read.
#[tokio::test(start_paused = true)]
async fn a_busy_reactor_stops_the_reading() {
    let (a, mut b) = duplex(4096);
    let (conn, driver) = Conn::new(&[ChannelDescriptor::new(1, 1)], unlimited());
    let (r, w) = split(a);
    tokio::spawn(driver.run(r, w, |_, _| std::future::pending()));
    let packet = data(1, true, 1024);
    let flood = async { while b.write_all(&packet).await.is_ok() {} };
    assert!(timeout(Duration::from_secs(5), flood).await.is_err());
    assert!(conn.status().recv.bytes < 2 * packet.len() as u64);
}
