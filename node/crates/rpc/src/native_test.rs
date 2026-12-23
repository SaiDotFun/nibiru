//! Follows the chain of a live Go node with this node's own stores, and then
//! sends the same requests to both. They need `go`.

use std::sync::Mutex;

use nibiru_bft::{EvidencePool, TxLimits};
use nibiru_bft_state::{init_chain_state, Genesis};
use nibiru_bft_types::proto::abci::*;
use nibiru_node_types::Error as AppError;

use super::*;
use crate::go_node::tests::GoProcess;
use crate::methods::Method;
use crate::server::tests::{compare, get, plain_requests, rpc, serve};
use crate::{Args, Config, Failure, GoNode, Server};

/// The application of the Go node.
struct GoApp(GoNode);

type AppResult<T> = std::result::Result<T, AppError>;

fn app_error(e: Error) -> AppError {
    AppError::Invalid(e.0)
}

impl Application for GoApp {
    fn info(&self, _: RequestInfo) -> AppResult<ResponseInfo> {
        self.0.app_info().map_err(app_error)
    }

    fn query(&self, request: RequestQuery) -> AppResult<ResponseQuery> {
        if request.path == "/refused" {
            return Err(AppError::Invalid("no such path".into()));
        }
        self.0.query(request).map_err(app_error)
    }

    fn check_tx(&self, request: RequestCheckTx) -> AppResult<ResponseCheckTx> {
        self.0.check_tx(request.tx).map_err(app_error)
    }

    fn init_chain(&self, _: RequestInitChain) -> AppResult<ResponseInitChain> {
        unreachable!("the test starts from the first header")
    }

    fn finalize_block(
        &self,
        request: RequestFinalizeBlock,
    ) -> AppResult<ResponseFinalizeBlock> {
        let results = self.0.results(request.height).map_err(app_error)?;
        Ok((*results.expect("the Go node ran this block")).clone())
    }

    fn commit(&self, _: RequestCommit) -> AppResult<ResponseCommit> {
        Ok(ResponseCommit::default())
    }
}

struct Empty;

impl EvidencePool for Empty {
    fn pending(&self, _: i64) -> (Vec<Evidence>, i64) {
        (vec![], 0)
    }
    fn check(&self, _: &[Evidence]) -> nibiru_bft::Result<()> {
        Ok(())
    }
    fn update(&self, _: &State, _: &[Evidence]) {}
    fn report_conflicting_votes(&self, _: Vote, _: Vote) {}
}

pub(crate) const NO_LIMITS: TxLimits = TxLimits {
    max_bytes: i64::MAX,
    max_gas: -1,
};

pub(crate) fn parts(
    store: Arc<Store>,
    app: Arc<dyn Application>,
    pool_config: PoolConfig,
    limits: TxLimits,
) -> Parts {
    let pool = Arc::new(Pool::new(app.clone(), pool_config.clone(), 0, limits));
    let executor = Arc::new(Executor::new(
        app.clone(),
        store.clone(),
        pool.clone(),
        Arc::new(Empty),
        None,
    ));
    Parts {
        store,
        executor,
        app,
        pool: Some(pool),
        pool_config,
        app_failed: Box::new(|e| panic!("{e}")),
        catching_up: Arc::default(),
        index: None,
        node_info: Default::default(),
        peer_listeners: vec!["Listener(@1.2.3.4:26656)".into()],
        switch: None,
        public_key: PublicKey([0; 32]),
    }
}

/// Runs every block of the Go node and stores it.
fn follow(go: &GoNode, url: &str, dir: &std::path::Path) -> NativeNode {
    let genesis = go.genesis().unwrap();
    let store = Arc::new(Store::open(&dir.join("bft.redb")).unwrap());
    let app = Arc::new(GoApp(GoNode::connect(url).unwrap()));
    let parts = parts(store.clone(), app, PoolConfig::default(), NO_LIMITS);
    let executor = parts.executor.clone();
    let node = NativeNode::new(parts, genesis.get().as_bytes()).unwrap();
    assert_eq!(node.heights().unwrap(), Heights::default());
    let mut committed = node.subscribe();

    let first = go.meta(1).unwrap().unwrap().header;
    let mut state = Genesis::from_json(genesis.get().as_bytes()).unwrap().state;
    state.version = first.version;
    let answer = ResponseInitChain {
        app_hash: first.app_hash,
        ..Default::default()
    };
    state = init_chain_state(state, &answer).unwrap();
    store.save_state(&state).unwrap();
    for height in 1..=go.heights().unwrap().latest {
        let (id, block) = go.block(height).unwrap().unwrap();
        let seen = go.commit(height).unwrap().unwrap().commit;
        executor.validate(&state, &block, true).unwrap();
        store
            .save_block(&block, &block.part_set(), &seen.into(), false)
            .unwrap();
        let block = Arc::new(block);
        state = executor.apply(&state, id.clone(), block.clone()).unwrap();
        let sent = committed.try_recv().unwrap();
        assert_eq!((&sent.id, &sent.block), (&id, &block));
        assert_eq!(node.results(height).unwrap().unwrap(), sent.results);
    }
    node
}

#[test]
fn answers_from_its_own_stores_as_the_go_node() {
    let url = &GoProcess::shared().url;
    let go = GoNode::connect(url).unwrap();
    let dir = tempfile::tempdir().unwrap();
    let node = Arc::new(follow(&go, url, dir.path()));
    let latest = go.heights().unwrap();
    assert_eq!(node.heights().unwrap(), latest);
    let latest = latest.latest;

    let mut requests = Vec::new();
    for name in [
        "health",
        "blockchain",
        "genesis",
        "genesis_chunked",
        "block",
        "block_by_hash",
        "block_results",
        "commit",
        "header",
        "header_by_hash",
        "validators",
        "consensus_params",
        "abci_info",
        "abci_query",
        "check_tx",
    ] {
        let method = Method::find(name).unwrap();
        requests.extend(plain_requests(method, latest));
    }
    for height in 1..=latest {
        let hash = hex::encode(go.meta(height).unwrap().unwrap().block_id.hash);
        requests.push(get(&format!("/block_by_hash?hash=0x{hash}")));
        requests.push(get(&format!("/header_by_hash?hash=0x{hash}")));
    }
    for target in [
        "/header_by_hash?hash=0x12",
        "/blockchain?minHeight=2&maxHeight=4",
        "/blockchain?minHeight=4&maxHeight=2",
        "/validators?page=2&per_page=1",
        "/abci_query?path=\"/echo\"&data=\"a<b\"&height=3&prove=true",
        "/abci_query?path=\"/store\"&data=\"name\"",
        "/check_tx?tx=\"a=b\"",
        "/check_tx?tx=\"bad\"",
        "/nothing",
    ] {
        requests.push(get(target));
    }
    requests.push(rpc("abci_query", r#"["/echo","00ff","7",true]"#));
    let server = Server::new(node.clone(), None, Config::default());
    let rust = serve(server);
    let address = url.strip_prefix("http://").unwrap();
    compare(address, &rust, &requests);

    // Heights that neither has.
    for height in [i64::MIN, -1, 0, latest + 5, i64::MAX] {
        assert_eq!(node.meta(height).unwrap(), None);
        assert_eq!(node.block(height).unwrap(), None);
        assert!(node.results(height).unwrap().is_none());
        assert_eq!(node.commit(height).unwrap(), None);
        assert_eq!(node.validators(height).unwrap(), None);
        assert_eq!(node.consensus_params(height).unwrap(), None);
    }
    assert_eq!(node.height_of(b"").unwrap(), None);

    let refused = node.query(RequestQuery {
        path: "/refused".into(),
        ..Default::default()
    });
    assert_eq!(refused.unwrap().code, 1, "an error is an answer");
    // The same chain and blocks, but not the identity of the Go node.
    let status = |node: &dyn ChainBackend| -> serde_json::Value {
        let args = Args::from_uri(Default::default());
        let status = crate::methods::call(node, "status", &args);
        serde_json::from_str(&status.unwrap().unwrap()).unwrap()
    };
    let (ours, theirs) = (status(&*node), status(&go));
    assert_eq!(ours["sync_info"], theirs["sync_info"]);
    let (info, go_info) = (&ours["node_info"], &theirs["node_info"]);
    assert_eq!(info["network"], go_info["network"]);
    assert_eq!(info["version"], go_info["version"]);
    let (versions, go_versions) =
        (&info["protocol_version"], &go_info["protocol_version"]);
    assert_eq!(versions["p2p"], go_versions["p2p"]);
    assert_eq!(versions["block"], go_versions["block"]);
    // Go keeps the version from its start, and block 2 changed it.
    let last = go.meta(latest).unwrap().unwrap().header;
    assert_eq!(versions["app"], last.version.app.to_string());
    assert_eq!(ours["validator_info"]["voting_power"], "0");

    let net = |node: &dyn ChainBackend| -> serde_json::Value {
        serde_json::from_str(node.net_info().unwrap().get()).unwrap()
    };
    let (mut net, go_net) = (net(&*node), net(&go));
    assert_eq!(
        net["listeners"],
        serde_json::json!(["Listener(@1.2.3.4:26656)"])
    );
    net["listeners"] = go_net["listeners"].clone();
    assert_eq!(net, go_net);

    // The next height is known only to a node that is not behind.
    node.parts.catching_up.store(true, Ordering::Relaxed);
    let next = [("height".into(), (latest + 1).to_string())].into();
    let next = crate::methods::call(&*node, "validators", &Args::from_uri(next));
    assert!(matches!(next, Err(Failure::Call(_))), "{next:?}");
}

#[test]
fn writes_the_genesis_document_as_go_does() {
    let vectors = include_str!("../testdata/genesis/vectors.jsonl");
    for line in vectors.lines() {
        let (file, served): (String, String) =
            serde_json::from_str(line).unwrap();
        let (chain_id, ours) = genesis_document(file.as_bytes()).unwrap();
        assert_eq!(chain_id, "a<b");
        assert_eq!(ours.get(), served, "{file}");
        let (_, again) = genesis_document(served.as_bytes()).unwrap();
        assert_eq!(again.get(), served);
    }
    assert!(vectors.lines().count() > 5);
    assert!(genesis_document(b"{}").is_err());
}

/// The application of `testdata/mempool/main.go`, which fails on "broken".
struct Rules;

impl Application for Rules {
    fn info(&self, _: RequestInfo) -> AppResult<ResponseInfo> {
        unreachable!()
    }
    fn query(&self, _: RequestQuery) -> AppResult<ResponseQuery> {
        unreachable!()
    }
    fn check_tx(&self, request: RequestCheckTx) -> AppResult<ResponseCheckTx> {
        let mut answer = ResponseCheckTx {
            gas_wanted: 1,
            ..Default::default()
        };
        if request.tx.starts_with(b"broken") {
            return Err(AppError::Store("disk".into()));
        } else if request.tx.starts_with(b"gas") {
            answer.gas_wanted = 99;
        } else if request.tx.starts_with(b"bad") {
            answer = ResponseCheckTx {
                code: 5,
                codespace: "rules".into(),
                log: "<bad>".into(),
                data: Bytes::from_static(b"d"),
                ..Default::default()
            };
        }
        Ok(answer)
    }
    fn init_chain(&self, _: RequestInitChain) -> AppResult<ResponseInitChain> {
        unreachable!()
    }
    fn finalize_block(
        &self,
        _: RequestFinalizeBlock,
    ) -> AppResult<ResponseFinalizeBlock> {
        unreachable!()
    }
    fn commit(&self, _: RequestCommit) -> AppResult<ResponseCommit> {
        unreachable!()
    }
}

#[test]
fn takes_and_refuses_transactions_as_go_does() {
    #[derive(Default, Deserialize)]
    #[serde(default)]
    struct Line {
        method: String,
        tx: String,
        limit: Option<i64>,
        result: String,
        error: String,
    }
    let dir = tempfile::tempdir().unwrap();
    let store = Arc::new(Store::open(&dir.path().join("bft.redb")).unwrap());
    let config = PoolConfig {
        size: 4,
        max_txs_bytes: 40,
        max_tx_bytes: 30,
        ..Default::default()
    };
    let limits = TxLimits {
        max_bytes: 25,
        max_gas: 10,
    };
    let small = parts(store, Arc::new(Rules), config, limits);
    let genesis =
        br#"{"genesis_time": "2024-01-02T03:04:05Z", "chain_id": "a"}"#;
    let node = NativeNode::new(small, genesis).unwrap();

    let recorded = include_str!("../testdata/mempool/recorded.jsonl");
    for line in recorded.lines() {
        let line: Line = serde_json::from_str(line).unwrap();
        let mut values = std::collections::HashMap::new();
        if !line.tx.is_empty() {
            values.insert("tx".into(), format!("\"{}\"", line.tx));
        }
        if let Some(limit) = line.limit {
            values.insert("limit".into(), limit.to_string());
        }
        let args = Args::from_uri(values);
        let answer = crate::methods::call(&node, &line.method, &args);
        let expected = match line.error.is_empty() {
            true => Ok(Some(line.result)),
            false => Err(Failure::Call(line.error)),
        };
        assert_eq!(answer, expected, "{} {}", line.method, line.tx);
    }
    assert_eq!(recorded.lines().count(), 20);

    // That pool is full now.
    let dir = tempfile::tempdir().unwrap();
    let store = Arc::new(Store::open(&dir.path().join("bft.redb")).unwrap());
    let mut parts = parts(store, Arc::new(Rules), PoolConfig::default(), limits);
    let failed = Arc::new(Mutex::new(Vec::new()));
    let log = failed.clone();
    parts.app_failed =
        Box::new(move |e| log.lock().unwrap().push(e.to_string()));
    let node = NativeNode::new(parts, genesis).unwrap();
    // Go says that it took this one.
    let refused = node.broadcast_tx(Bytes::from_static(b"gas")).unwrap_err();
    assert_eq!(refused.0, "gas wanted 99 is greater than max gas 10");
    assert!(failed.lock().unwrap().is_empty());

    // The node hears about a broken application both times.
    let broken = Bytes::from_static(b"broken");
    assert!(node.broadcast_tx(broken.clone()).is_err());
    assert!(node.broadcast_tx_async(broken).is_err());
    assert_eq!(failed.lock().unwrap().len(), 2);
}
