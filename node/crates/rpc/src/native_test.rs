//! Follows the chain of a live Go node with this node's own stores, and then
//! sends the same requests to both. They need `go`.

use nibiru_bft::{EvidencePool, TxLimits, TxPool, TxPoolGuard};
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

impl TxPool for Empty {
    fn lock(&self) -> Box<dyn TxPoolGuard + '_> {
        Box::new(Empty)
    }
    fn reap(&self, _: i64, _: i64) -> Vec<Bytes> {
        vec![]
    }
}

impl TxPoolGuard for Empty {
    fn update(
        &mut self,
        _: i64,
        _: &[Bytes],
        _: &[ExecTxResult],
        _: TxLimits,
    ) -> nibiru_bft::Result<()> {
        Ok(())
    }
}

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

/// Runs every block of the Go node and stores it.
fn follow(go: &GoNode, url: &str, dir: &std::path::Path) -> NativeNode {
    let genesis = go.genesis().unwrap();
    let store = Arc::new(Store::open(&dir.join("bft.redb")).unwrap());
    let app = Arc::new(GoApp(GoNode::connect(url).unwrap()));
    let executor = Arc::new(Executor::new(
        app.clone(),
        store.clone(),
        Arc::new(Empty),
        Arc::new(Empty),
        None,
    ));
    let parts = Parts {
        store: store.clone(),
        executor: executor.clone(),
        app,
        catching_up: Arc::default(),
    };
    let node = NativeNode::new(parts, genesis.get().as_bytes()).unwrap();
    assert_eq!(node.heights().unwrap(), Heights::default());
    let mut committed = node.subscribe();

    let first = go.meta(1).unwrap().unwrap().header;
    let mut state =
        Genesis::from_json(genesis.get().as_bytes()).unwrap().state;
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
    let status = node.status().unwrap_err();
    assert_eq!(status.0, "this node does not serve its status yet");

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
        let ours = genesis_document(file.as_bytes()).unwrap();
        assert_eq!(ours.get(), served, "{file}");
        let again = genesis_document(served.as_bytes()).unwrap();
        assert_eq!(again.get(), served);
    }
    assert!(vectors.lines().count() > 5);
    assert!(genesis_document(b"{}").is_err());
}
