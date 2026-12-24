use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use nibiru_bft_state::{Genesis, Store};
use nibiru_bft_types::proto::abci::*;
use nibiru_bft_wal::FileSigner;
use nibiru_node_abci::Application;
use nibiru_node_types::Result;

use crate::test_locks::released;
use crate::validator::file_signer;
use crate::{Config, Node, Role};

const MAINNET: &str = "cataclysm-1";
const OTHER: &str = "other-1";

/// Names its chain, or says nothing about it if that is empty.
pub(crate) struct App(pub(crate) &'static str);

impl Application for App {
    fn info(&self, _: RequestInfo) -> Result<ResponseInfo> {
        Ok(Default::default())
    }
    fn query(&self, _: RequestQuery) -> Result<ResponseQuery> {
        Ok(ResponseQuery {
            value: self.0.as_bytes().into(),
            ..Default::default()
        })
    }
    fn check_tx(&self, _: RequestCheckTx) -> Result<ResponseCheckTx> {
        Ok(Default::default())
    }
    fn init_chain(&self, _: RequestInitChain) -> Result<ResponseInitChain> {
        Ok(Default::default())
    }
    fn finalize_block(
        &self,
        _: RequestFinalizeBlock,
    ) -> Result<ResponseFinalizeBlock> {
        Ok(Default::default())
    }
    fn commit(&self, _: RequestCommit) -> Result<ResponseCommit> {
        Ok(Default::default())
    }
}

/// The only validator has another key than this node.
pub(crate) fn genesis(chain_id: &str) -> String {
    let key = format!("{}=", "A".repeat(43));
    format!(
        r#"{{
            "genesis_time": "2026-01-01T00:00:00Z",
            "chain_id": "{chain_id}",
            "initial_height": "1",
            "validators": [{{
                "pub_key": {{
                    "type": "tendermint/PubKeyEd25519",
                    "value": "{key}"
                }},
                "power": "10",
                "name": ""
            }}],
            "app_hash": ""
        }}"#
    )
}

pub(crate) fn home(chain_id: &str) -> (tempfile::TempDir, Config) {
    let dir = tempfile::tempdir().unwrap();
    let mut config = Config {
        home: dir.path().into(),
        ..Default::default()
    };
    // Announces an address, as every node must, but does not listen.
    config.p2p.laddr = String::new();
    config.p2p.external_address = "127.0.0.1:26656".into();
    std::fs::create_dir_all(dir.path().join("config")).unwrap();
    std::fs::create_dir_all(dir.path().join("data")).unwrap();
    std::fs::write(config.genesis_file(), genesis(chain_id)).unwrap();
    (dir, config)
}

fn make_signer(config: &Config) {
    let base = &config.base;
    FileSigner::load_or_generate(
        &config.home.join(&base.priv_validator_key_file),
        &config.home.join(&base.priv_validator_state_file),
    )
    .unwrap();
    released();
}

/// Every file below `dir` except this node's database.
fn files(dir: &Path) -> BTreeMap<PathBuf, Vec<u8>> {
    let mut found = BTreeMap::new();
    for entry in std::fs::read_dir(dir).unwrap() {
        let path = entry.unwrap().path();
        if path.is_dir() {
            found.extend(files(&path));
        } else if !path.ends_with("bft.redb") {
            let content = std::fs::read(&path).unwrap();
            found.insert(path, content);
        }
    }
    found
}

/// The validator does not start, and leaves every file as it is.
async fn refuses(config: &Config, app: App) {
    for with_signer in [false, true] {
        if with_signer {
            make_signer(config);
        }
        let before = files(&config.home);
        let started =
            Node::start(config, Arc::new(App(app.0)), Role::Validator).await;
        let error = started.err().expect("it must not start").to_string();
        assert!(error.contains("not enabled on mainnet yet"), "{error}");
        assert_eq!(files(&config.home), before);
    }
}

#[tokio::test]
async fn a_validator_refuses_the_mainnet_genesis() {
    let (_dir, config) = home(MAINNET);
    refuses(&config, App("")).await;
    refuses(&config, App(OTHER)).await;
    assert!(!config.database().exists());
}

#[tokio::test]
async fn a_validator_refuses_a_mainnet_application() {
    let (_dir, config) = home(OTHER);
    refuses(&config, App(MAINNET)).await;
    assert!(!config.database().exists());
}

#[tokio::test]
async fn a_validator_refuses_a_stored_mainnet_state() {
    let (_dir, config) = home(OTHER);
    let mainnet = Genesis::from_json(genesis(MAINNET).as_bytes()).unwrap();
    let store = Store::open(&config.database()).unwrap();
    store.save_state(&mainnet.state).unwrap();
    drop(store);
    released();
    refuses(&config, App("")).await;
}

#[tokio::test(flavor = "multi_thread")]
async fn a_follower_starts_on_mainnet() {
    let (_dir, config) = home(MAINNET);
    let app = Arc::new(App(MAINNET));
    let node = Node::start(&config, app, Role::Follower).await.unwrap();
    node.stop().await.unwrap();
}

#[tokio::test(flavor = "multi_thread")]
async fn a_validator_starts_on_other_chains() {
    for app in [App(""), App(OTHER)] {
        let (_dir, config) = home(OTHER);
        make_signer(&config);
        let node = Node::start(&config, Arc::new(app), Role::Validator)
            .await
            .unwrap();
        node.stop().await.unwrap();
    }
}

/// Without peers the node does not get past block sync.
#[tokio::test(flavor = "multi_thread")]
async fn a_syncing_validator_lets_no_other_signer_have_its_key() {
    let (_dir, config) = home(OTHER);
    make_signer(&config);
    let app = Arc::new(App(OTHER));
    let node = Node::start(&config, app, Role::Validator).await.unwrap();
    let error = file_signer(&config).err().expect("a second signer");
    let error = error.to_string();
    assert!(error.contains("another signer is using it"), "{error}");
    let log = config.home.join(&config.consensus.wal_file);
    assert!(!log.exists(), "consensus has not started");

    node.stop().await.unwrap();
    released();
    file_signer(&config).expect("the key is free again");
}
