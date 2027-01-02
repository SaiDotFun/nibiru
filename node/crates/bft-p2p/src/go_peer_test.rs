//! Tests against a live Go node built from `bft/p2p`. They need `go`.

use std::path::PathBuf;
use std::process::Stdio;
use std::sync::Arc;
use std::time::Duration;

use bytes::Bytes;
use nibiru_bft_crypto::NodeKey;
use prost::Message;
use tokio::io::{AsyncBufReadExt, BufReader};
use tokio::process::{Child, Command};
use tokio::sync::mpsc::Receiver;
use tokio::time::timeout;

use crate::*;

const CH: u8 = 0x42;

fn gopeer(args: &[&str]) -> Command {
    let repo = concat!(env!("CARGO_MANIFEST_DIR"), "/../../..");
    let mut cmd = Command::new("go");
    cmd.args(["run", "./node/crates/bft-p2p/testdata/gopeer"])
        .args(args);
    cmd.current_dir(repo)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped());
    cmd
}

/// A running Go node. Dropping it closes its standard input, which ends it.
struct GoPeer {
    _process: Child,
    addr: NetAddress,
}

async fn start_go(args: &[&str]) -> GoPeer {
    let mut process = gopeer(args).spawn().expect("these tests need `go`");
    let mut line = String::new();
    BufReader::new(process.stdout.take().unwrap())
        .read_line(&mut line)
        .await
        .unwrap();
    let addr = NetAddress::resolve(line.trim())
        .await
        .expect("gopeer failed, see its output");
    GoPeer {
        _process: process,
        addr,
    }
}

fn temp_file(name: &str) -> PathBuf {
    std::env::temp_dir().join(format!("bft-p2p-{}-{name}", std::process::id()))
}

/// Starts both sides and connects them.
async fn connect(
    name: &str,
    arg: &str,
    conn: ConnConfig,
) -> (GoPeer, Switch, Receiver<PeerEvent>, Arc<Peer>) {
    let key_file = temp_file(name);
    let go = start_go(&["-key", key_file.to_str().unwrap(), arg]).await;
    std::fs::remove_file(&key_file).unwrap();
    let key = NodeKey(nibiru_bft_crypto::PrivateKey::generate());
    let (switch, mut events, _) = start_rust(key, conn).await;
    switch.dial(go.addr).await.unwrap();
    let PeerEvent::Up(peer) = next(&mut events).await else {
        panic!()
    };
    (go, switch, events, peer)
}

/// Pings often enough for a short test to cover several.
fn quick_pings() -> ConnConfig {
    ConnConfig {
        ping_interval: Duration::from_secs(1),
        pong_timeout: Duration::from_millis(500),
        ..Default::default()
    }
}

async fn start_rust(
    key: NodeKey,
    conn: ConnConfig,
) -> (Switch, Receiver<PeerEvent>, NetAddress) {
    let id = NodeId::from(key.0.public());
    let config = SwitchConfig {
        conn,
        allow_duplicate_ip: true,
        ..Default::default()
    };
    let info = NodeInfo::new(id, "net", "rust", "tcp://127.0.0.1:26656");
    let mut builder = SwitchBuilder::new(config, key.0, info);
    let events = builder
        .register(&[ChannelDescriptor::new(CH, 1)], 10)
        .unwrap();
    let (switch, addr) = builder
        .start(Some(([127, 0, 0, 1], 0).into()))
        .await
        .unwrap();
    (switch, events, NetAddress::new(id, addr.unwrap()))
}

async fn next(events: &mut Receiver<PeerEvent>) -> PeerEvent {
    timeout(Duration::from_secs(20), events.recv())
        .await
        .unwrap()
        .unwrap()
}

/// Sends messages of several sizes, checks the echoes, then stays connected
/// through a few pings from both sides.
async fn talk(peer: &Peer, events: &mut Receiver<PeerEvent>) {
    assert_eq!(peer.info().moniker, "gopeer");
    assert_eq!((peer.info().app_version, &*peer.info().tx_index), (7, "on"));
    for len in [1, 1000, 1024, 5000, 1 << 20] {
        let msg = Bytes::from(vec![len as u8; len].encode_to_vec());
        assert!(peer.send(CH, msg.clone()).await);
        match next(events).await {
            PeerEvent::Message {
                channel: CH, bytes, ..
            } => assert!(bytes == msg, "{len}"),
            _ => panic!("expected the echo of {len} bytes"),
        }
    }
    assert!(timeout(Duration::from_millis(3500), events.recv())
        .await
        .is_err());
    assert!(peer.is_running());
}

#[tokio::test(flavor = "multi_thread")]
async fn dials_a_go_node() {
    let key_file = temp_file("dial.json");
    let go = start_go(&["-key", key_file.to_str().unwrap()]).await;
    // The key file Go wrote gives the same ID here.
    let key = NodeKey::load(&key_file).unwrap();
    std::fs::remove_file(&key_file).unwrap();
    assert_eq!(NodeId::from(key.0.public()), go.addr.id);

    let key = NodeKey(nibiru_bft_crypto::PrivateKey::generate());
    let (switch, mut events, _) = start_rust(key, quick_pings()).await;
    switch.dial(go.addr).await.unwrap();
    let PeerEvent::Up(peer) = next(&mut events).await else {
        panic!()
    };
    assert!(peer.is_outbound());
    talk(&peer, &mut events).await;
    drop(go);
    assert!(matches!(
        next(&mut events).await,
        PeerEvent::Down {
            reason: Some(_),
            ..
        }
    ));
}

#[tokio::test(flavor = "multi_thread")]
async fn accepts_a_go_node() {
    let (_switch, mut events, addr) = start_rust(
        NodeKey(nibiru_bft_crypto::PrivateKey::generate()),
        quick_pings(),
    )
    .await;
    // Go loads a key file written here.
    let key_file = temp_file("accept.json");
    let key = NodeKey::load_or_generate(&key_file).unwrap();
    let args = [
        "-key",
        key_file.to_str().unwrap(),
        "-dial",
        &addr.to_string(),
    ];
    let go = start_go(&args).await;
    std::fs::remove_file(&key_file).unwrap();
    assert_eq!(NodeId::from(key.0.public()), go.addr.id);

    let PeerEvent::Up(peer) = next(&mut events).await else {
        panic!()
    };
    assert!(!peer.is_outbound());
    assert_eq!(peer.id(), go.addr.id);
    talk(&peer, &mut events).await;
}

#[tokio::test(flavor = "multi_thread")]
async fn refuses_a_go_node_of_another_network() {
    let key_file = temp_file("network.json");
    let go =
        start_go(&["-key", key_file.to_str().unwrap(), "-network", "other"])
            .await;
    std::fs::remove_file(&key_file).unwrap();
    let key = NodeKey(nibiru_bft_crypto::PrivateKey::generate());
    let (switch, _events, _) = start_rust(key, quick_pings()).await;
    assert!(matches!(
        switch.dial(go.addr).await,
        Err(Error::Incompatible(_))
    ));
}

/// A Go node that sends as fast as it can, while our reactor takes nothing:
/// we hold the ten events of the queue and one more, and leave the rest to TCP.
#[tokio::test(flavor = "multi_thread")]
async fn a_flood_waits_for_the_reactor() {
    let (_go, _switch, mut events, peer) =
        connect("flood.json", "-flood", ConnConfig::default()).await;
    tokio::time::sleep(Duration::from_secs(2)).await;
    let held = peer.status().recv.bytes;
    assert!((1_000_000..1_300_000).contains(&held), "{held}");
    for _ in 0..50 {
        let event = next(&mut events).await;
        assert!(
            matches!(event, PeerEvent::Message { bytes, .. } if bytes.len() > 100_000)
        );
    }
    assert!(peer.is_running() && peer.status().recv.bytes > 5_000_000);
}

/// Prints how fast a Go node can send to us without rate limits. Run it with
/// `cargo test --release -p nibiru-bft-p2p -- --ignored --nocapture`.
#[tokio::test(flavor = "multi_thread")]
#[ignore = "a measurement"]
async fn measures_receiving_from_go() {
    let config = ConnConfig {
        recv_rate: 0,
        ..Default::default()
    };
    let (_go, _switch, mut events, peer) =
        connect("speed.json", "-flood", config).await;
    let begin = std::time::Instant::now();
    let mut messages = 0;
    while begin.elapsed() < Duration::from_secs(5) {
        next(&mut events).await;
        messages += 1;
    }
    let rate = peer.status().recv.average_rate / 1e6;
    println!("{messages} messages of 100 kB in 5 s, {rate:.0} MB/s on the wire");
}

/// A Go node that stops reading: our queue fills, sends are refused, and the
/// missing pong ends the connection.
#[tokio::test(flavor = "multi_thread")]
async fn drops_a_go_node_that_stops_reading() {
    let (_go, _switch, mut events, peer) =
        connect("stall.json", "-stall", quick_pings()).await;
    let msg = Bytes::from(vec![0u8; 100_000].encode_to_vec());
    let mut taken = 0;
    while peer.is_running() {
        taken += usize::from(peer.try_send(CH, msg.clone()));
        tokio::time::sleep(Duration::from_millis(1)).await;
    }
    let PeerEvent::Down { reason, .. } = next(&mut events).await else {
        panic!()
    };
    assert!(reason.unwrap().ends_with("timed out"));
    // What fit in the socket buffers and one queue slot, not all we tried.
    assert!(taken < 200, "{taken}");
}

#[tokio::test]
async fn classifies_addresses_like_go() {
    let ips = [
        "0.0.0.0",
        "0.1.2.3",
        "1.2.3.4",
        "8.8.8.8",
        "10.0.0.1",
        "100.64.0.1",
        "127.0.0.1",
        "169.254.1.1",
        "172.15.0.1",
        "172.16.0.1",
        "172.31.255.255",
        "172.32.0.1",
        "192.0.2.1",
        "192.168.0.1",
        "224.0.0.1",
        "255.255.255.255",
        "[::]",
        "[::1]",
        "[::ffff:10.0.0.1]",
        "[::ffff:1.2.3.4]",
        "[2001::1]",
        "[2001:10::1]",
        "[2001:1f::1]",
        "[2001:20::1]",
        "[2001:db8::1]",
        "[2001:db9::1]",
        "[2002::1]",
        "[2600::1]",
        "[64:ff9b::1]",
        "[fc00::1]",
        "[fdff::1]",
        "[fe00::1]",
        "[fe80::1]",
        "[fe80:0:0:1::1]",
        "[ff02::1]",
        "[fd87:d87e:eb43::1]",
    ];
    let addrs: Vec<String> = ips
        .iter()
        .map(|ip| format!("{}@{ip}:26656", NodeId([0xab; 20])))
        .collect();
    let args: Vec<&str> = ["-classify", "--"]
        .into_iter()
        .chain(addrs.iter().map(|a| &**a))
        .collect();
    let out = gopeer(&args).output().await.unwrap();
    let go: Vec<serde_json::Value> =
        serde_json::from_slice(&out.stdout).unwrap();
    assert_eq!(go.len(), addrs.len());
    for (input, go) in addrs.iter().zip(go) {
        let a = NetAddress::resolve(input).await.unwrap();
        let ours = serde_json::json!({
            "Text": a.to_string(), "Valid": a.valid(), "Local": a.local(),
            "Routable": a.routable(),
        });
        assert_eq!(ours, go, "{input}");
        assert_eq!(NetAddress::from_proto(&a.to_proto()).unwrap(), a);
    }
}
