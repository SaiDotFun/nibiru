use nibiru_bft_types::proto::decode;
use nibiru_bft_types::proto::types as pb;

use super::*;
use crate::jsonrpc::encode;

/// `testdata/json` wrote the expected JSON from the same bytes.
#[test]
fn writes_evidence_and_blocks_as_go_does() {
    let vectors = include_str!("../../bft-types/testdata/vectors.json");
    let vectors: serde_json::Value = serde_json::from_str(vectors).unwrap();
    let bytes = |kind: &str| -> Vec<Vec<u8>> {
        let all = vectors[kind].as_array().unwrap().iter();
        let hex = all.filter_map(|v| v["pb"].as_str());
        hex.map(|text| hex::decode(text).unwrap()).collect()
    };
    let mut expected = include_str!("../testdata/json/vectors.jsonl").lines();
    for bytes in bytes("evidence") {
        let evidence: pb::Evidence = decode(&bytes).unwrap();
        let evidence = Evidence::try_from(evidence).unwrap();
        let json = expected.next().unwrap();
        assert_eq!(encode(&Go(&evidence)), json);
        let read: Go<Evidence> = serde_json::from_str(json).unwrap();
        assert_eq!(read.0, evidence);
    }
    for bytes in bytes("blocks") {
        let block: pb::Block = decode(&bytes).unwrap();
        let block = Block::try_from(block).unwrap();
        let json = expected.next().unwrap();
        assert_eq!(encode(&Go(&block)), json);
        let read: Go<Block> = serde_json::from_str(json).unwrap();
        assert_eq!(read.0.hash(), block.hash());
    }
    assert_eq!(expected.next(), None);
}
