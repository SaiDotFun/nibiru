use std::net::TcpListener;
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft_p2p::NodeId;
use nibiru_bft_pex::PEX_CHANNEL;
use tokio::time::{sleep, timeout};

use crate::mainnet_test::{home, App};
use crate::{Config, Node, Role};

/// Settings of a node on loopback, which has no peers yet.
fn settings() -> (tempfile::TempDir, Config) {
    let (dir, mut config) = home("peers-1");
    let free = TcpListener::bind("127.0.0.1:0").unwrap();
    config.p2p.laddr = format!("tcp://{}", free.local_addr().unwrap());
    config.p2p.external_address = String::new();
    config.p2p.allow_duplicate_ip = true;
    config.p2p.addr_book_strict = false;
    (dir, config)
}

async fn start(config: &Config) -> Node {
    let app = Arc::new(App(""));
    Node::start(config, app, Role::Follower).await.unwrap()
}

fn id(node: &Node) -> NodeId {
    node.switch.info().id
}

/// What others put in their settings to reach `node`.
fn address(node: &Node, config: &Config) -> String {
    format!("{}@{}", id(node), config.advertised())
}

async fn until_connected(node: &Node, peer: NodeId) {
    let wait = async {
        while node.switch.peer(&peer).is_none() {
            sleep(Duration::from_millis(10)).await;
        }
    };
    timeout(Duration::from_secs(20), wait)
        .await
        .expect("connects");
}

#[tokio::test(flavor = "multi_thread")]
async fn finds_a_second_peer_through_the_first() {
    let (_a, config_a) = settings();
    let a = start(&config_a).await;

    let (_b, mut config_b) = settings();
    config_b.p2p.persistent_peers = address(&a, &config_a);
    let b = start(&config_b).await;
    until_connected(&a, id(&b)).await;

    let (_c, mut config_c) = settings();
    config_c.p2p.seeds = address(&a, &config_a);
    let c = start(&config_c).await;
    until_connected(&c, id(&b)).await;

    let b_id = id(&b).to_string();
    for node in [c, b, a] {
        node.stop().await.unwrap();
    }
    // The next start knows it without asking.
    let book = config_c.home.join(&config_c.p2p.addr_book_file);
    assert!(std::fs::read_to_string(book).unwrap().contains(&b_id));
}

#[tokio::test(flavor = "multi_thread")]
async fn trades_no_addresses_if_pex_is_off() {
    for pex in [true, false] {
        let (_dir, mut config) = settings();
        config.p2p.pex = pex;
        let node = start(&config).await;
        assert_eq!(node.switch.info().channels.contains(&PEX_CHANNEL), pex);
        node.stop().await.unwrap();
        let book = config.home.join(&config.p2p.addr_book_file);
        assert_eq!(book.exists(), pex);
    }
}
