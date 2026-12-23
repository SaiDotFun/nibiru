//! Results encoded byte for byte as the Go node encodes them.

use base64::prelude::{Engine as _, BASE64_STANDARD};
use nibiru_search_types::{Event, TxRecord};
use serde::Serialize;
use sha2::{Digest, Sha256};

/// Serializes like Go's `encoding/json`, which also escapes HTML characters.
pub fn encode(value: &impl Serialize) -> String {
    let plain = serde_json::to_string(value).expect("results have string keys");
    let mut out = String::with_capacity(plain.len());
    let mut copied = 0;
    // These characters occur only inside strings.
    for (at, found) in
        plain.match_indices(['<', '>', '&', '\u{2028}', '\u{2029}'])
    {
        out.push_str(&plain[copied..at]);
        let c = found.chars().next().expect("a match is not empty");
        out.push_str(&format!("\\u{:04x}", u32::from(c)));
        copied = at + found.len();
    }
    out.push_str(&plain[copied..]);
    out
}

/// Go encodes an empty protobuf byte field as null.
fn bytes(value: &[u8]) -> Option<String> {
    (!value.is_empty()).then(|| BASE64_STANDARD.encode(value))
}

pub fn hash(value: &[u8]) -> String {
    hex::encode_upper(value)
}

#[derive(Serialize)]
pub struct Tx<'a> {
    hash: String,
    height: String,
    index: u32,
    tx_result: TxResult<'a>,
    tx: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    proof: Option<TxProof>,
}

#[derive(Serialize)]
struct TxResult<'a> {
    code: u32,
    data: Option<String>,
    log: &'a str,
    info: &'a str,
    gas_wanted: String,
    gas_used: String,
    events: Vec<TxEvent<'a>>,
    codespace: &'a str,
}

#[derive(Serialize)]
struct TxEvent<'a> {
    r#type: &'a str,
    attributes: Vec<TxAttribute<'a>>,
}

#[derive(Serialize)]
struct TxAttribute<'a> {
    key: &'a str,
    value: &'a str,
    index: bool,
}

impl<'a> Tx<'a> {
    pub fn new(height: u64, tx: &'a TxRecord, proof: Option<TxProof>) -> Self {
        let event = |e: &'a Event| TxEvent {
            r#type: &e.kind,
            attributes: e
                .attributes
                .iter()
                .map(|a| TxAttribute {
                    key: &a.key,
                    value: &a.value,
                    index: a.index,
                })
                .collect(),
        };
        Tx {
            hash: hash(&tx.hash),
            height: height.to_string(),
            index: tx.index,
            tx_result: TxResult {
                code: tx.code,
                data: bytes(&tx.data),
                log: &tx.log,
                info: &tx.info,
                gas_wanted: tx.gas_wanted.to_string(),
                gas_used: tx.gas_used.to_string(),
                events: tx.events.iter().map(event).collect(),
                codespace: &tx.codespace,
            },
            tx: bytes(&tx.bytes),
            proof,
        }
    }
}

#[derive(Serialize)]
pub struct TxSearch<'a> {
    pub txs: Vec<Tx<'a>>,
    pub total_count: String,
}

/// Inclusion of a transaction in the block's data hash.
#[derive(Debug, Serialize)]
pub struct TxProof {
    root_hash: String,
    data: Option<String>,
    proof: MerkleProof,
}

#[derive(Debug, Serialize)]
struct MerkleProof {
    total: String,
    index: String,
    leaf_hash: String,
    aunts: Vec<String>,
}

type Hash = [u8; 32];

impl TxProof {
    /// `txs` are all transactions of the block. `index` must be one of them.
    pub fn new(txs: &[Vec<u8>], index: usize) -> Self {
        let leaf = |tx: &Vec<u8>| -> Hash {
            Sha256::new()
                .chain_update([0])
                .chain_update(Sha256::digest(tx))
                .finalize()
                .into()
        };
        let leaves: Vec<Hash> = txs.iter().map(leaf).collect();
        let mut aunts = Vec::new();
        let root = prove(&leaves, index, &mut aunts);
        TxProof {
            root_hash: hash(&root),
            data: bytes(&txs[index]),
            proof: MerkleProof {
                total: txs.len().to_string(),
                index: index.to_string(),
                leaf_hash: BASE64_STANDARD.encode(leaves[index]),
                aunts: aunts.iter().map(|a| BASE64_STANDARD.encode(a)).collect(),
            },
        }
    }
}

fn inner(left: Hash, right: Hash) -> Hash {
    Sha256::new()
        .chain_update([1])
        .chain_update(left)
        .chain_update(right)
        .finalize()
        .into()
}

/// The left subtree holds the largest power of two below the leaf count.
fn split(leaves: &[Hash]) -> (&[Hash], &[Hash]) {
    leaves.split_at(leaves.len().next_power_of_two() / 2)
}

fn root(leaves: &[Hash]) -> Hash {
    if let [leaf] = leaves {
        return *leaf;
    }
    let (left, right) = split(leaves);
    inner(root(left), root(right))
}

/// Returns the root and collects the siblings of the leaf's path, lowest first.
fn prove(leaves: &[Hash], index: usize, aunts: &mut Vec<Hash>) -> Hash {
    if let [leaf] = leaves {
        return *leaf;
    }
    let (left, right) = split(leaves);
    if index < left.len() {
        let (node, aunt) = (prove(left, index, aunts), root(right));
        aunts.push(aunt);
        inner(node, aunt)
    } else {
        let (node, aunt) = (prove(right, index - left.len(), aunts), root(left));
        aunts.push(aunt);
        inner(aunt, node)
    }
}

#[cfg(test)]
#[path = "json_test.rs"]
mod tests;
