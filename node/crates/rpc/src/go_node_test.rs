//! Tests against a live Go node. They need `go`.

use std::io::{BufRead, BufReader};
use std::process::{Child, Command, Stdio};

use super::*;

/// A running Go node. Dropping it closes its standard input, which ends it.
pub struct GoProcess {
    process: Child,
    pub url: String,
}

impl GoProcess {
    /// One node for all tests that only read. It ends with the test process.
    pub fn shared() -> &'static Self {
        static NODE: OnceLock<GoProcess> = OnceLock::new();
        NODE.get_or_init(Self::start)
    }

    pub fn start() -> Self {
        let repo = concat!(env!("CARGO_MANIFEST_DIR"), "/../../..");
        let mut process = Command::new("go")
            .args(["run", "./node/crates/rpc/testdata/gonode"])
            .current_dir(repo)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()
            .expect("these tests need `go`");
        let out = BufReader::new(process.stdout.take().unwrap());
        let url = out
            .lines()
            .map_while(std::io::Result::ok)
            .find(|line| line.starts_with("http://"))
            .expect("the Go node failed, see its output");
        Self { process, url }
    }
}

impl Drop for GoProcess {
    fn drop(&mut self) {
        drop(self.process.stdin.take());
        let _ = self.process.wait();
    }
}

#[test]
fn reads_and_writes_through_a_go_node() {
    let process = GoProcess::start();
    let node = GoNode::connect(&process.url).unwrap();
    let mut blocks = node.subscribe();

    // Whole and unchanged: the hash and the parts follow from the content.
    let heights = node.heights().unwrap();
    assert!(heights.base == 1 && heights.latest >= 5, "{heights:?}");
    let mut absent = 0;
    for height in 1..=heights.latest {
        let (id, block) = node.block(height).unwrap().unwrap();
        assert_eq!(block.hash(), id.hash);
        assert_eq!(block.part_set().header(), &id.parts);
        let meta = node.meta(height).unwrap().unwrap();
        assert_eq!(meta, BlockMeta::new(&block, &block.part_set()));
        assert_eq!(node.height_of(&id.hash).unwrap(), Some(height));
        let commit = node.commit(height).unwrap().unwrap();
        assert_eq!(commit.canonical, height < heights.latest);
        assert_eq!(commit.commit.block_id, id);
        absent += commit
            .commit
            .signatures
            .iter()
            .filter(|s| s.flag == BlockIdFlag::Absent)
            .count();
        let validators = node.validators(height).unwrap().unwrap();
        let set = ValidatorSet::from_existing(validators).unwrap();
        assert_eq!(set.hash(), block.header.validators_hash);
        let params = node.consensus_params(height).unwrap().unwrap();
        assert_eq!(params.hash(), block.header.consensus_hash);
        let results = node.results(height).unwrap().unwrap();
        assert_eq!(results.tx_results.len(), block.txs.len());
        if let Some(next) = node.meta(height + 1).unwrap() {
            assert_eq!(
                results_hash(&results.tx_results),
                next.header.last_results_hash
            );
            assert_eq!(results.app_hash, next.header.app_hash);
        }
    }
    assert!(absent > 0, "no commit has a gap");

    // Heights that the node does not have.
    for height in [-1, 0, heights.latest + 5] {
        assert_eq!(node.meta(height).unwrap(), None);
        assert_eq!(node.block(height).unwrap(), None);
        assert!(node.results(height).unwrap().is_none());
        assert_eq!(node.commit(height).unwrap(), None);
        assert_eq!(node.validators(height).unwrap(), None);
        assert_eq!(node.consensus_params(height).unwrap(), None);
    }
    assert!(node.validators(heights.latest + 1).unwrap().is_some());
    assert_eq!(node.height_of(&[7; 32]).unwrap(), None);

    let status = node.status().unwrap();
    assert!(!status.catching_up);
    let genesis: Value =
        serde_json::from_str(node.genesis().unwrap().get()).unwrap();
    assert_eq!(genesis["chain_id"], status.node_info.network);
    assert_eq!(node.peer_count().unwrap(), 0);
    assert_eq!(node.app_info().unwrap().last_block_height, heights.latest);

    // The application sees the path and the data as they were given.
    let answer = node
        .query(abci::RequestQuery {
            path: "/echo".into(),
            data: Bytes::from_static(&[0, 255, b'"']),
            height: 3,
            prove: true,
        })
        .unwrap();
    assert_eq!((answer.code, answer.height), (3, 3));
    assert_eq!(answer.key[..], [0, 255, b'"']);
    assert_eq!(answer.info, "true");

    // A new transaction, from the mempool to a block.
    let tx = Bytes::from_static(b"fresh=1");
    assert_eq!(node.check_tx(tx.clone()).unwrap().code, 0);
    assert_ne!(
        node.broadcast_tx(Bytes::from_static(b"bad")).unwrap().code,
        0
    );
    assert_eq!(node.broadcast_tx(tx.clone()).unwrap().code, 0);
    let again = node.broadcast_tx(tx.clone()).unwrap_err();
    assert!(again.0.contains("already exists in cache"), "{again}");
    let block = loop {
        let block = blocks.blocking_recv().unwrap();
        if block.block.txs.contains(&tx) {
            break block;
        }
    };
    assert_eq!(block.id.hash, block.block.hash());
    assert_eq!(block.results.tx_results.len(), 1);
    let height = block.block.header.height;

    let hash = merkle::sha256(&tx);
    let found = loop {
        if let Some(found) = node.tx(&hash).unwrap() {
            break found;
        }
        std::thread::sleep(POLL);
    };
    assert_eq!((found.height, found.tx), (height, tx));
    assert_eq!(found.result.as_ref(), block.results.tx_results.first());
    assert_eq!(node.height_of_eth_tx(&hash).unwrap(), Some(height));
    assert_eq!(node.tx(&[7; 32]).unwrap(), None);
    assert_eq!(node.height_of_eth_tx(&[7; 32]).unwrap(), None);

    node.broadcast_tx_async(Bytes::from_static(b"async=1"))
        .unwrap();
    assert!(node.mempool(0).unwrap().txs.is_empty());
    node.mempool(5).unwrap();
}

/// CosmJS sends gRPC paths through `abci_query`, the simulation of a
/// transaction included. `testdata/appquery` recorded these from the Nibiru
/// app behind a Go node.
#[test]
fn keeps_the_app_queries_of_cosmjs() {
    use crate::methods::{query, Method};

    let recorded = include_str!("../testdata/appquery/recorded.jsonl");
    let mut codes = Vec::new();
    for line in recorded.lines() {
        let line: Value = serde_json::from_str(line).unwrap();
        let read = |field: &str| -> Value {
            serde_json::from_str(line[field].as_str().unwrap()).unwrap()
        };
        let params = read("request")["params"].clone();
        let data = hex::decode(params["data"].as_str().unwrap()).unwrap();
        let expected = line["response"].as_str().unwrap();
        let (start, result) = expected.split_once(r#""result":"#).unwrap();
        assert!(start.starts_with(r#"{"jsonrpc":"2.0""#));
        let result = result.trim_end().strip_suffix('}').unwrap();

        // The arguments reach the app as they are, and its answer the client.
        let method = Method::find("abci_query").unwrap();
        let raw = serde_json::value::to_raw_value(&params).unwrap();
        let args = Args::from_json(Some(&raw), method.args).unwrap();
        let request = query(&args).unwrap();
        assert_eq!(request.path, params["path"].as_str().unwrap());
        assert_eq!(request.data, data);
        let answer: AbciQuery = serde_json::from_str(result).unwrap();
        assert_eq!(encode(&answer), result);
        codes.push(answer.response.code);
    }
    assert_eq!(codes.len(), 4);
    assert!(codes[0] == 0 && codes[1] != 0 && codes[2] == 0, "{codes:?}");
}
