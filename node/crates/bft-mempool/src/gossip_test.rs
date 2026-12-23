//! Transactions between nodes over real connections on this machine.

use std::sync::atomic::Ordering::SeqCst;
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft::{TxLimits, TxPool};
use nibiru_bft_crypto::PrivateKey;
use nibiru_bft_p2p::{
    ConnConfig, NetAddress, NodeId, NodeInfo, Switch, SwitchBuilder,
    SwitchConfig,
};
use nibiru_bft_types::Bytes;
use tokio::task::{spawn_blocking, JoinHandle};
use tokio::time::{sleep, timeout};

use crate::gossip::encode;
use crate::testapp::App;
use crate::{channel, gossip, Config, Pool};

struct Node {
    app: Arc<App>,
    pool: Arc<Pool>,
    switch: Switch,
    addr: NetAddress,
    running: JoinHandle<Result<(), nibiru_bft::BoxError>>,
}

async fn start(height: i64) -> Node {
    start_with(height, Config::default(), &[]).await
}

async fn start_with(
    height: i64,
    config: Config,
    unconditional: &[NodeId],
) -> Node {
    let app = Arc::new(App::default());
    let limits = TxLimits {
        max_bytes: i64::MAX,
        max_gas: -1,
    };
    let pool = Arc::new(Pool::new(app.clone(), config.clone(), height, limits));
    let key = PrivateKey::generate();
    let id = NodeId::from(key.public());
    let info = NodeInfo::new(id, "chain", "test", "tcp://127.0.0.1:26656");
    let settings = SwitchConfig {
        allow_duplicate_ip: true,
        unconditional: unconditional.iter().copied().collect(),
        conn: ConnConfig {
            send_rate: 0,
            recv_rate: 0,
            ..Default::default()
        },
        ..Default::default()
    };
    let mut builder = SwitchBuilder::new(settings, key, info);
    let events = builder.register(&[channel(&config)], 100).unwrap();
    let listen = Some(([127, 0, 0, 1], 0).into());
    let (switch, addr) = builder.start(listen).await.unwrap();
    let running = tokio::spawn(gossip(events, pool.clone()));
    let addr = NetAddress::new(id, addr.unwrap());
    Node {
        app,
        pool,
        switch,
        addr,
        running,
    }
}

async fn reaches(pool: &Pool, txs: usize) {
    let wait = async {
        while pool.size().0 < txs {
            sleep(Duration::from_millis(5)).await;
        }
    };
    timeout(Duration::from_secs(20), wait)
        .await
        .expect("arrives");
}

fn tx(n: usize) -> Bytes {
    format!("tx {n}").into()
}

/// a - b - c, so that b has to pass on what a sends.
#[tokio::test(flavor = "multi_thread")]
async fn spreads_in_order_and_not_back() {
    let (a, b, c) = (start(0).await, start(0).await, start(0).await);
    // Some from before the connection, some from after it.
    (0..50).for_each(|n| drop(a.pool.check_tx(tx(n), None).unwrap()));
    a.switch.dial(b.addr).await.unwrap();
    b.switch.dial(c.addr).await.unwrap();
    (50..200).for_each(|n| drop(a.pool.check_tx(tx(n), None).unwrap()));

    reaches(&c.pool, 200).await;
    let sent: Vec<_> = (0..200).map(tx).collect();
    assert_eq!(b.pool.reap(-1, -1), sent);
    assert_eq!(c.pool.reap(-1, -1), sent);
    // The application of each node checked each once.
    for node in [&a, &b, &c] {
        assert_eq!(node.app.checked.load(SeqCst), 200);
    }

    for node in [a, b, c] {
        node.switch.stop().await;
        node.running.await.unwrap().unwrap();
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn waits_for_a_peer_that_is_behind() {
    let (a, b) = (start(10).await, start(0).await);
    a.pool.check_tx(tx(0), None).unwrap();
    a.switch.dial(b.addr).await.unwrap();
    let peer = a.switch.peer(&b.addr.id).unwrap();
    peer.set_height(8);
    sleep(Duration::from_millis(300)).await;
    assert_eq!(b.pool.size().0, 0);
    peer.set_height(9);
    reaches(&b.pool, 1).await;
}

#[tokio::test(flavor = "multi_thread")]
async fn sends_to_the_next_peer_when_one_leaves() {
    let config = Config {
        max_gossip_others: 1,
        ..Config::default()
    };
    let (b, c, d) = (start(0).await, start(0).await, start(0).await);
    let a = start_with(0, config, &[d.addr.id]).await;
    a.pool.check_tx(tx(0), None).unwrap();
    a.switch.dial(b.addr).await.unwrap();
    reaches(&b.pool, 1).await;
    a.switch.dial(c.addr).await.unwrap();
    // It gets all of them, whatever the limit.
    a.switch.dial(d.addr).await.unwrap();
    reaches(&d.pool, 1).await;
    sleep(Duration::from_millis(300)).await;
    assert_eq!(c.pool.size().0, 0);
    a.switch.peer(&b.addr.id).unwrap().stop();
    reaches(&c.pool, 1).await;
}

#[tokio::test(flavor = "multi_thread")]
async fn drops_a_peer_that_sends_nonsense() {
    let (a, b) = (start(0).await, start(0).await);
    a.switch.dial(b.addr).await.unwrap();
    let peer = a.switch.peer(&b.addr.id).unwrap();
    assert!(peer.send(0x30, Bytes::from_static(b"\x0a\x00")).await);
    let closed = timeout(Duration::from_secs(20), peer.closed());
    closed.await.expect("disconnected");
}

/// While a block is applied, `a` sends more than its room, and then `c` sends
/// one transaction.
#[tokio::test(flavor = "multi_thread")]
async fn a_flood_does_not_crowd_out_others() {
    let (a, b, c) = (start(0).await, start(0).await, start(0).await);
    a.switch.dial(b.addr).await.unwrap();
    let block = b.pool.lock();
    let flooder = a.switch.peer(&b.addr.id).unwrap();
    for n in 0..8 {
        let large = Bytes::from(vec![n; 1_000_000]);
        assert!(flooder.send(0x30, encode(large)).await);
    }
    // Messages keep their order, so once this one ends the connection, all of
    // the others were handled.
    assert!(flooder.send(0x30, Bytes::from_static(b"\x0a\x00")).await);
    let closed = timeout(Duration::from_secs(20), flooder.closed());
    closed.await.expect("disconnected");

    c.switch.dial(b.addr).await.unwrap();
    let honest = c.switch.peer(&b.addr.id).unwrap();
    assert!(honest.send(0x30, encode(tx(0))).await);
    sleep(Duration::from_millis(300)).await;
    drop(block);
    let arrives = async {
        while b.pool.reap(-1, -1).last() != Some(&tx(0)) {
            sleep(Duration::from_millis(5)).await;
        }
    };
    timeout(Duration::from_secs(20), arrives)
        .await
        .expect("the honest one arrives");
    let txs = b.pool.size().0;
    assert!(
        (2..8).contains(&txs),
        "some of the flood was dropped: {txs}"
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn ends_with_an_error_if_the_application_fails() {
    let (a, b) = (start(0).await, start(0).await);
    a.switch.dial(b.addr).await.unwrap();
    b.app.fails.store(true, SeqCst);
    a.pool.check_tx(tx(0), None).unwrap();
    let ended = timeout(Duration::from_secs(20), b.running).await;
    let error = ended.expect("ends").unwrap().unwrap_err();
    assert!(error.to_string().contains("the disk is full"), "{error}");
}

/// The transaction comes from this node's own user, and there are no peers.
#[tokio::test(flavor = "multi_thread")]
async fn ends_if_the_application_fails_for_a_local_transaction() {
    let node = start(0).await;
    node.app.fails.store(true, SeqCst);
    node.pool.check_tx(tx(0), None).unwrap_err();
    let ended = timeout(Duration::from_secs(20), node.running).await;
    let error = ended.expect("ends").unwrap().unwrap_err();
    assert!(error.to_string().contains("the disk is full"), "{error}");

    let node = start(0).await;
    // The application panics if it is asked now.
    node.app.in_block.store(true, SeqCst);
    let pool = node.pool.clone();
    let checked = spawn_blocking(move || pool.check_tx(tx(0), None)).await;
    assert!(checked.unwrap_err().is_panic());
    let ended = timeout(Duration::from_secs(20), node.running).await;
    let error = ended.expect("ends").unwrap().unwrap_err();
    assert!(error.to_string().contains("panicked"), "{error}");
}

#[tokio::test(flavor = "multi_thread")]
async fn ends_with_an_error_if_the_application_panics() {
    let (a, b) = (start(0).await, start(0).await);
    a.switch.dial(b.addr).await.unwrap();
    // The application panics if it is asked now.
    b.app.in_block.store(true, SeqCst);
    a.pool.check_tx(tx(0), None).unwrap();
    let ended = timeout(Duration::from_secs(20), b.running).await;
    assert!(ended.expect("ends").unwrap().is_err());
}
