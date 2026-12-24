use nibiru_bft_state::SocketClient;
use nibiru_bft_types::proto::abci::RequestQuery;

use super::*;
use crate::node_test::{reach, start as start_node, Localnet};
use crate::Role;

/// Must match the constant in `testdata/localnet/snapshots.go`.
const SNAPSHOT_INTERVAL: i64 = 20;

fn valid() -> Settings {
    Settings {
        enable: true,
        rpc_servers: "127.0.0.1:1, 127.0.0.1:2".into(),
        trust_height: 5,
        trust_hash: "AB".repeat(32),
        ..Default::default()
    }
}

#[test]
fn reads_the_section_that_go_writes() {
    let config: Config = toml::from_str(
        r#"
        [statesync]
        enable = true
        rpc_servers = "a:1,b:2"
        trust_height = 7
        trust_hash = "ABCD"
        trust_period = "112h0m0s"
        discovery_time = "20s"
        temp_dir = ""
        chunk_request_timeout = "1m10s"
        chunk_fetchers = "6"
        max_snapshot_chunks = 50
        "#,
    )
    .unwrap();
    let settings = config.statesync;
    assert!(settings.enable);
    assert_eq!(list(&settings.rpc_servers).count(), 2);
    assert_eq!((settings.trust_height, &*settings.trust_hash), (7, "ABCD"));
    assert_eq!(settings.trust_period, Duration::from_secs(112 * 3600));
    let limits = settings.limits();
    assert_eq!(limits.discovery_time, Duration::from_secs(20));
    assert_eq!(limits.chunk_request_timeout, Duration::from_secs(70));
    assert_eq!((limits.chunk_fetchers, limits.max_snapshot_chunks), (6, 50));

    let plain: Config =
        toml::from_str("[statesync]\nchunk_fetchers = 3").unwrap();
    assert_eq!(plain.statesync.chunk_fetchers, 3);
    assert!(!plain.statesync.enable, "off unless asked for");
}

#[test]
fn refuses_the_settings_that_go_refuses() {
    assert_eq!(valid().trust().unwrap().height, 5);
    let zero = Duration::ZERO;
    let short = Duration::from_secs(4);
    let bad: [(&str, fn(&mut Settings, Duration), Duration); 11] = [
        ("rpc_servers", |s, _| s.rpc_servers = String::new(), zero),
        ("rpc_servers", |s, _| s.rpc_servers = "a:1".into(), zero),
        ("trust_height", |s, _| s.trust_height = 0, zero),
        ("trust_hash", |s, _| s.trust_hash = String::new(), zero),
        ("trust_hash", |s, _| s.trust_hash = "AB".into(), zero),
        ("trust_hash", |s, _| s.trust_hash = "x".repeat(64), zero),
        ("trust_period", |s, time| s.trust_period = time, zero),
        ("discovery_time", |s, time| s.discovery_time = time, short),
        (
            "chunk_request_timeout",
            |s, time| s.chunk_request_timeout = time,
            short,
        ),
        ("chunk_fetchers", |s, _| s.chunk_fetchers = 0, zero),
        (
            "max_snapshot_chunks",
            |s, _| s.max_snapshot_chunks = 0,
            zero,
        ),
    ];
    for (name, change, time) in bad {
        let mut settings = valid();
        change(&mut settings, time);
        let reason = settings.trust().unwrap_err().to_string();
        assert!(reason.contains(name), "{name}: {reason}");
    }
    let no_wait = Settings {
        discovery_time: zero,
        ..valid()
    };
    assert!(no_wait.trust().is_ok(), "zero means one attempt");
}

/// Restores from a snapshot of Go validators, follows them, and does the same
/// after a restart without restoring again.
#[tokio::test(flavor = "multi_thread")]
async fn restores_from_a_go_localnet_and_follows_it() {
    let home = tempfile::tempdir().unwrap();
    let net = Localnet::start(home.path(), &[]);
    // The light client needs two blocks after the snapshot.
    net.reach(SNAPSHOT_INTERVAL + 2).await;
    let trusted = net.get("block?height=2");
    let mut config = Config::load(home.path()).unwrap();
    config.statesync = Settings {
        // One validator in both roles. `bft-light` tests other witnesses.
        rpc_servers: format!("{0},{0}", net.rpc),
        trust_height: 2,
        trust_hash: trusted["block_id"]["hash"].as_str().unwrap().into(),
        discovery_time: Duration::from_secs(5),
        ..valid()
    };

    let genesis = std::fs::read(config.genesis_file()).unwrap();
    let genesis = Genesis::from_json(&genesis).unwrap().state;
    let wrong = Settings {
        trust_hash: "AB".repeat(32),
        ..config.statesync.clone()
    };
    let nobody = Settings {
        rpc_servers: valid().rpc_servers,
        ..config.statesync.clone()
    };
    for settings in [wrong, nobody] {
        let refused = settings.trusted_states(&genesis).await.err();
        let reason = refused.expect("no trusted header").to_string();
        assert!(reason.contains("statesync.trust_hash"), "{reason}");
    }

    let node = start_node(&config, Role::Follower).await;
    reach(&net, &node, SNAPSHOT_INTERVAL + 1).await;
    let base = node.store.base().unwrap();
    assert!(base > SNAPSHOT_INTERVAL, "synced blocks from {base}");
    assert_eq!(base % SNAPSHOT_INTERVAL, 1, "first block after a snapshot");
    let commit = node.store.seen_commit(base - 1).unwrap();
    assert_eq!(commit.unwrap().height, base - 1);
    reach(&net, &node, net.height() + 5).await;

    // From before the snapshot, so the node never saw it in a block. The
    // localnet may skip the keys after the first.
    let app = SocketClient::connect(&config.base.proxy_app).unwrap();
    let query = RequestQuery {
        data: "key0".into(),
        ..Default::default()
    };
    let value = app.query(query).unwrap().value;
    assert_eq!(value, "x");
    node.stop().await.unwrap();
    crate::test_locks::released();

    net.reach(net.height() + 5).await;
    let node = start_node(&config, Role::Follower).await;
    let last = net.height() + 5;
    reach(&net, &node, last).await;
    let store = node.store.clone();
    node.stop().await.unwrap();
    assert_eq!(store.base().unwrap(), base, "restored again");
    for height in base..=last {
        let go = net.get(&format!("block?height={height}"));
        let meta = store.meta(height).unwrap().unwrap();
        let hex = |bytes: &[u8]| hex::encode_upper(bytes);
        assert_eq!(go["block_id"]["hash"], hex(&meta.block_id.hash));
        assert_eq!(
            go["block"]["header"]["app_hash"],
            hex(&meta.header.app_hash)
        );
    }
}
