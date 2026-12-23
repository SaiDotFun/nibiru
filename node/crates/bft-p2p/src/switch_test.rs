use super::*;
use tokio::sync::mpsc::Receiver;

const CH: u8 = 0x42;

struct Node {
    switch: Switch,
    events: Receiver<PeerEvent>,
    addr: NetAddress,
}

fn config() -> SwitchConfig {
    SwitchConfig {
        allow_duplicate_ip: true,
        ..Default::default()
    }
}

fn builder(
    config: SwitchConfig,
    network: &str,
) -> (SwitchBuilder, Receiver<PeerEvent>, NodeId) {
    let key = PrivateKey::generate();
    let id = NodeId::from(key.public());
    let info = NodeInfo::new(id, network, "test", "tcp://127.0.0.1:26656");
    let mut builder = SwitchBuilder::new(config, key, info);
    let events = builder
        .register(&[ChannelDescriptor::new(CH, 1)], 100)
        .unwrap();
    (builder, events, id)
}

async fn start(config: SwitchConfig, network: &str) -> Node {
    let (builder, events, id) = builder(config, network);
    let (switch, addr) = builder
        .start(Some(([127, 0, 0, 1], 0).into()))
        .await
        .unwrap();
    Node {
        switch,
        events,
        addr: NetAddress::new(id, addr.unwrap()),
    }
}

impl Node {
    async fn next(&mut self) -> PeerEvent {
        timeout(Duration::from_secs(20), self.events.recv())
            .await
            .unwrap()
            .unwrap()
    }

    async fn up(&mut self) -> Arc<Peer> {
        match self.next().await {
            PeerEvent::Up(peer) => peer,
            _ => panic!("expected Up"),
        }
    }

    async fn message(&mut self) -> Bytes {
        match self.next().await {
            PeerEvent::Message {
                channel: CH, bytes, ..
            } => bytes,
            _ => panic!("expected a message"),
        }
    }

    async fn down(&mut self) -> Option<String> {
        match self.next().await {
            PeerEvent::Down { reason, .. } => reason,
            _ => panic!("expected Down"),
        }
    }
}

#[tokio::test]
async fn connects_talks_and_stops() {
    let (mut a, mut b) =
        (start(config(), "net").await, start(config(), "net").await);
    a.switch.dial(b.addr).await.unwrap();
    let (at_a, at_b) = (a.up().await, b.up().await);
    assert!(at_a.is_outbound() && !at_b.is_outbound());
    assert_eq!((at_a.id(), at_b.id()), (b.addr.id, a.addr.id));
    let counts = PeerCounts {
        outbound: 1,
        ..Default::default()
    };
    assert_eq!(a.switch.counts(), counts);
    assert!(matches!(
        a.switch.dial(b.addr).await,
        Err(Error::AlreadyConnected(_))
    ));

    a.switch.broadcast(CH, "to b".into());
    assert_eq!(b.message().await, "to b");
    assert!(at_b.send(CH, "to a".into()).await);
    assert_eq!(a.message().await, "to a");

    assert!(at_b.try_send(CH, "last".into()));
    at_b.finish();
    assert_eq!(b.down().await, None);
    assert_eq!(a.message().await, "last");
    assert_eq!(a.down().await.unwrap(), Error::Closed.to_string());
    at_a.closed().await;

    // The same nodes can connect again, and stopping closes the queue.
    while a.switch.dial(b.addr).await.is_err() {
        sleep(Duration::from_millis(5)).await;
    }
    b.up().await;
    b.switch.stop().await;
    assert!(b.switch.peers().is_empty());
    assert!(b.events.recv().await.is_none());
}

#[tokio::test]
async fn refuses_peers_it_cannot_use() {
    let a = start(config(), "net").await;
    let other = start(config(), "other").await;
    assert!(matches!(
        a.switch.dial(other.addr).await,
        Err(Error::Incompatible(_))
    ));
    assert!(matches!(
        a.switch.dial(a.addr).await,
        Err(Error::ConnectedToSelf)
    ));

    let b = start(config(), "net").await;
    let wrong = NetAddress {
        id: other.addr.id,
        ..b.addr
    };
    assert!(matches!(
        a.switch.dial(wrong).await,
        Err(Error::WrongId { .. })
    ));
    assert!(a.switch.peers().is_empty() && b.switch.peers().is_empty());
}

#[tokio::test]
async fn limits_inbound_peers_and_ips() {
    let full = start(
        SwitchConfig {
            max_inbound: 1,
            ..config()
        },
        "net",
    )
    .await;
    let (first, second) =
        (start(config(), "net").await, start(config(), "net").await);
    first.switch.dial(full.addr).await.unwrap();
    // The second connection waits in the backlog, so its handshake times out.
    assert!(second.switch.dial(full.addr).await.is_err());
    assert_eq!(full.switch.counts().inbound, 1);

    let mut strict = start(
        SwitchConfig {
            allow_duplicate_ip: false,
            ..config()
        },
        "net",
    )
    .await;
    first.switch.dial(strict.addr).await.unwrap();
    strict.up().await;
    assert!(second.switch.dial(strict.addr).await.is_err());
    assert_eq!(strict.switch.peers().len(), 1);
}

#[tokio::test]
async fn redials_a_persistent_peer_that_failed() {
    let mut b = start(config(), "net").await;
    let mut a = start(
        SwitchConfig {
            persistent: vec![b.addr],
            ..config()
        },
        "net",
    )
    .await;
    a.up().await;
    let at_b = b.up().await;
    at_b.stop_for_error("bad vote");
    assert_eq!(b.down().await.unwrap(), "bad vote");
    a.down().await;
    assert!(a.up().await.is_persistent());
    b.up().await;
}

#[tokio::test]
async fn an_unconditional_peer_does_not_need_a_slot() {
    let mut a = start(config(), "net").await;
    let full = SwitchConfig {
        max_inbound: 0,
        unconditional: HashSet::from([a.addr.id]),
        ..config()
    };
    let mut full = start(full, "net").await;
    a.switch.dial(full.addr).await.unwrap();
    assert!(full.up().await.is_unconditional());
    assert!(!a.up().await.is_unconditional());
}

/// A connection that never speaks is dropped and frees its slot.
#[tokio::test]
async fn drops_silent_connections() {
    let short = Duration::from_millis(100);
    let config = SwitchConfig {
        max_inbound: 1,
        handshake_timeout: short,
        ..config()
    };
    let mut node = start(config, "net").await;
    let _silent = TcpStream::connect(node.addr.socket_addr()).await.unwrap();
    let peer = start(super::tests::config(), "net").await;
    peer.switch.dial(node.addr).await.unwrap();
    node.up().await;
}

#[tokio::test]
async fn refuses_a_bad_setup() {
    let (mut taken, _events, _) = builder(config(), "net");
    assert!(taken.register(&[ChannelDescriptor::new(CH, 1)], 1).is_err());
    let key = PrivateKey::generate();
    let info = NodeInfo::new(NodeId([1; 20]), "net", "test", "127.0.0.1:1");
    let wrong = SwitchBuilder::new(config(), key, info).start(None).await;
    assert!(matches!(wrong, Err(Error::Setup(_))));
}

#[test]
fn redials_quickly_then_backs_off() {
    let secs: Vec<_> = [0, 1, 19, 20, 21, 27, 500]
        .map(|n| redial_delay(n).as_secs())
        .into();
    assert_eq!(secs, [0, 5, 5, 3, 9, 3600, 3600]);
}
