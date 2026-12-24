use super::*;
use std::path::{Path, PathBuf};
use std::process::Stdio;

use nibiru_bft_crypto::PrivateKey;
use nibiru_bft_p2p::{NodeInfo, SwitchConfig};
use tokio::io::{AsyncBufReadExt, BufReader};
use tokio::process::{Child, Command};
use tokio::time::{sleep, timeout};

struct Node {
    switch: Switch,
    book: Arc<AddrBook>,
    addr: NetAddress,
    path: PathBuf,
}

impl Drop for Node {
    fn drop(&mut self) {
        let _ = std::fs::remove_file(&self.path);
    }
}

fn quick() -> PexConfig {
    PexConfig {
        period: Duration::from_millis(500),
        ..Default::default()
    }
}

fn temp(key: &PrivateKey) -> PathBuf {
    std::env::temp_dir()
        .join(format!("bft-pex-{}.json", NodeId::from(key.public())))
}

/// A node on loopback that knows `book`.
async fn start(config: PexConfig, book: &[NetAddress]) -> Node {
    let key = PrivateKey::generate();
    let id = NodeId::from(key.public());
    // Peers learn our address from the node info, so the port must be known.
    let free = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let listen = free.local_addr().unwrap();
    drop(free);
    let path = temp(&key);
    let known = Arc::new(
        AddrBook::open(path.clone(), false, id, HashSet::new()).unwrap(),
    );
    for addr in book {
        known.add(*addr, *addr).unwrap();
    }
    let info = NodeInfo::new(id, "net", "rust", &format!("tcp://{listen}"));
    let switch = SwitchConfig {
        allow_duplicate_ip: true,
        ..Default::default()
    };
    let mut builder = SwitchBuilder::new(switch, key, info);
    let pex = Pex::register(&mut builder, known.clone(), config).unwrap();
    let (switch, _) = builder.start(Some(listen)).await.unwrap();
    tokio::spawn(pex.run(switch.clone()));
    Node {
        switch,
        book: known,
        addr: NetAddress::new(id, listen),
        path,
    }
}

/// Addresses on loopback where nobody listens.
fn dead(n: u8) -> Vec<NetAddress> {
    let at = |i| NetAddress {
        id: NodeId([i; 20]),
        ip: [127, 0, 1, i].into(),
        port: 1,
    };
    (1..=n).map(at).collect()
}

async fn until(what: &str, ok: impl Fn() -> bool) {
    let wait = async {
        while !ok() {
            sleep(Duration::from_millis(10)).await;
        }
    };
    timeout(Duration::from_secs(20), wait)
        .await
        .unwrap_or_else(|_| panic!("never {what}"));
}

#[tokio::test(flavor = "multi_thread")]
async fn finds_peers_through_a_seed() {
    let (a, b) = (start(quick(), &[]).await, start(quick(), &[]).await);
    let seed = start(
        PexConfig {
            seed_mode: true,
            ..quick()
        },
        &[a.addr, b.addr],
    )
    .await;
    let new = start(
        PexConfig {
            seeds: vec![seed.addr],
            ..quick()
        },
        &[],
    )
    .await;
    until("connected to both", || {
        [&a, &b]
            .iter()
            .all(|n| new.switch.peer(&n.addr.id).is_some())
    })
    .await;
    // The seed answered once and hung up.
    until("left by the seed", || {
        seed.switch
            .peer(&new.addr.id)
            .is_none_or(|p| p.is_outbound())
    })
    .await;
    assert!(seed.book.contains(&new.addr.id));

    new.switch.stop().await;
    until("saved", || new.path.exists()).await;
}

#[tokio::test(flavor = "multi_thread")]
async fn two_new_nodes_that_know_only_each_other_stay_connected() {
    let (a, b) = (start(quick(), &[]).await, start(quick(), &[]).await);
    a.book.add(b.addr, b.addr).unwrap();
    b.book.add(a.addr, a.addr).unwrap();
    // The two ends of one connection.
    let connected = || {
        let ends = (a.switch.peer(&b.addr.id), b.switch.peer(&a.addr.id));
        matches!(ends, (Some(a), Some(b)) if a.is_outbound() != b.is_outbound())
    };
    until("connected", connected).await;
    sleep(quick().period * 3).await;
    assert!(connected(), "did not stay connected");
}

#[tokio::test(flavor = "multi_thread")]
async fn a_node_without_peers_dials_soon() {
    let b = start(quick(), &[]).await;
    let config = PexConfig {
        period: Duration::from_secs(20),
        ..Default::default()
    };
    // The first round is at most 2 s away, a later one would be at least 15 s.
    let a = start(config, &[b.addr]).await;
    let connected = until("connected", || a.switch.peer(&b.addr.id).is_some());
    timeout(Duration::from_secs(10), connected).await.unwrap();
}

#[test]
fn the_time_between_rounds_varies_within_bounds() {
    let period = Duration::from_secs(30);
    let waits: Vec<_> = (0..1000).map(|_| until_round(period)).collect();
    let (least, most) = (waits.iter().min(), waits.iter().max());
    let (least, most) = (*least.unwrap(), *most.unwrap());
    // Peers refuse requests that come faster than a third of the period.
    assert!(least >= period.mul_f64(0.75) && least > period / 3);
    assert!(most <= period.mul_f64(1.25));
    assert!(most - least > period.mul_f64(0.4), "{least:?} to {most:?}");

    // The first round comes sooner, most of all for a node without peers.
    for (alone, limit) in [(true, period / 10), (false, period)] {
        let waits = (0..1000).map(|_| until_first_round(period, alone));
        let most = waits.max().unwrap();
        assert!(most <= limit && most > limit / 2, "{most:?} of {limit:?}");
    }
}

/// A peer without the reactor, to send what an honest one would not.
async fn raw_peer(to: &Node) -> (Switch, mpsc::Receiver<PeerEvent>, Arc<Peer>) {
    let key = PrivateKey::generate();
    let info = NodeInfo::new(key.public().into(), "net", "raw", "127.0.0.1:9");
    let config = SwitchConfig {
        allow_duplicate_ip: true,
        ..Default::default()
    };
    let mut builder = SwitchBuilder::new(config, key, info);
    let mut events = builder
        .register(&[ChannelDescriptor::new(PEX_CHANNEL, 1)], 100)
        .unwrap();
    let (switch, _) = builder.start(None).await.unwrap();
    switch.dial(to.addr).await.unwrap();
    let Some(PeerEvent::Up(peer)) = events.recv().await else {
        panic!()
    };
    (switch, events, peer)
}

#[tokio::test(flavor = "multi_thread")]
async fn bans_peers_that_abuse_it() {
    let slow = PexConfig {
        period: Duration::from_secs(3600),
        ..Default::default()
    };
    let node = start(slow, &dead(5)).await;

    let (raw, mut events, peer) = raw_peer(&node).await;
    let id = raw.info().id;
    until("added", || node.book.contains(&id)).await;
    for _ in 0..2 {
        assert!(
            peer.send(PEX_CHANNEL, encode(Sum::PexRequest(PexRequest {})))
                .await
        );
        let Some(PeerEvent::Message { bytes, .. }) = events.recv().await else {
            panic!()
        };
        let Some(Sum::PexAddrs(answer)) = Message::decode(bytes).unwrap().sum
        else {
            panic!()
        };
        assert_eq!(answer.addrs.len(), 6);
    }
    assert!(
        peer.send(PEX_CHANNEL, encode(Sum::PexRequest(PexRequest {})))
            .await
    );
    peer.closed().await;
    assert!(node.book.is_banned(&id));

    let (raw, _events, peer) = raw_peer(&node).await;
    let id = raw.info().id;
    until("added", || node.book.contains(&id)).await;
    let addrs = vec![dead(9)[8].to_proto()];
    assert!(
        peer.send(PEX_CHANNEL, encode(Sum::PexAddrs(PexAddrs { addrs })))
            .await
    );
    peer.closed().await;
    assert!(node.book.is_banned(&id) && !node.book.contains(&dead(9)[8].id));
}

/// A live Go node with the peer exchange. It ends when dropped.
struct GoPex {
    process: Child,
    addr: NetAddress,
}

async fn start_go(book: &Path, dial: Option<NetAddress>) -> GoPex {
    let mut cmd = Command::new("go");
    cmd.args(["run", "./node/crates/bft-pex/testdata/gopex", "-book"])
        .arg(book);
    if let Some(addr) = dial {
        cmd.arg("-dial").arg(addr.to_string());
    }
    cmd.current_dir(concat!(env!("CARGO_MANIFEST_DIR"), "/../../.."));
    let mut process = cmd
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .expect("this test needs `go`");
    let mut line = String::new();
    BufReader::new(process.stdout.take().unwrap())
        .read_line(&mut line)
        .await
        .unwrap();
    let addr = NetAddress::resolve(line.trim())
        .await
        .expect("gopex failed, see its output");
    GoPex { process, addr }
}

/// Both sides start with different addresses and end up with all of them.
async fn trade_with_go(go_dials: bool) {
    let all = dead(12);
    let node = start(quick(), &all[..6]).await;
    let go_path = temp(&PrivateKey::generate());
    let go_id = NodeId([0xdd; 20]);
    let go_book =
        AddrBook::open(go_path.clone(), false, go_id, HashSet::new()).unwrap();
    for addr in &all[6..] {
        go_book.add(*addr, *addr).unwrap();
    }
    go_book.save().unwrap();
    let go = start_go(&go_path, go_dials.then_some(node.addr)).await;
    if !go_dials {
        node.switch.dial(go.addr).await.unwrap();
    }
    until("got Go's addresses", || {
        all.iter().all(|a| node.book.contains(&a.id))
    })
    .await;
    until("asked Go twice", || node.switch.peer(&go.addr.id).is_some()).await;
    sleep(Duration::from_secs(3)).await;
    assert!(node.switch.peer(&go.addr.id).is_some(), "Go hung up");

    // Go saves its book when its input closes.
    let GoPex { mut process, .. } = go;
    drop(process.stdin.take());
    assert!(process.wait().await.unwrap().success());
    let saved =
        AddrBook::open(go_path.clone(), false, go_id, HashSet::new()).unwrap();
    std::fs::remove_file(go_path).unwrap();
    for addr in all.iter().chain([&node.addr]) {
        assert!(saved.contains(&addr.id), "Go did not learn {addr}");
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn trades_addresses_with_a_go_node_it_dials() {
    trade_with_go(false).await;
}

#[tokio::test(flavor = "multi_thread")]
async fn trades_addresses_with_a_go_node_that_dials() {
    trade_with_go(true).await;
}
