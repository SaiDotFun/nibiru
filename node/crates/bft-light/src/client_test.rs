use super::*;
use std::sync::{Arc, Mutex};

use ed25519_consensus::SigningKey;
use nibiru_bft_types::{
    BlockId, Bytes, PartSetHeader, PublicKey, Validator, ValidatorSet, Version,
    Vote, VoteType, BLOCK_PROTOCOL,
};

const START: i64 = 1_700_000_000;

fn at(seconds: i64) -> Time {
    Time::new(START + seconds, 0).unwrap()
}

/// Blocks from height 1, ten seconds apart. Each has four validators, and one
/// of them changes at every height. `fork` changes what blocks say from there.
pub(crate) fn chain(length: i64, fork: Option<i64>) -> Vec<LightBlock> {
    let key = |i: i64| SigningKey::from([i as u8 + 1; 32]);
    let set = |height: i64| {
        let validator = |i| {
            Validator::new(PublicKey(key(i).verification_key().to_bytes()), 10)
        };
        ValidatorSet::new((height..height + 4).map(validator).collect()).unwrap()
    };
    let mut blocks = vec![];
    let mut last_block_id = BlockId::default();
    for height in 1..=length {
        let validator_set = set(height);
        let forked = fork.is_some_and(|fork| height >= fork);
        let header = Header {
            version: Version {
                block: BLOCK_PROTOCOL,
                app: 0,
            },
            chain_id: "chain".into(),
            height,
            time: at(height * 10),
            last_block_id,
            validators_hash: validator_set.hash(),
            next_validators_hash: set(height + 1).hash(),
            consensus_hash: ConsensusParams::default().hash(),
            app_hash: Bytes::from(if forked { "fork" } else { "app" }),
            proposer_address: Bytes::from_static(&[1; 20]),
            ..Default::default()
        };
        let block_id = BlockId {
            hash: header.hash(),
            parts: PartSetHeader {
                total: 1,
                hash: Bytes::from_static(&[7; 32]),
            },
        };
        let sign = |(i, val): (usize, &Validator)| {
            let mut vote = Vote {
                vote_type: VoteType::Precommit,
                height,
                round: 0,
                block_id: block_id.clone(),
                timestamp: header.time,
                validator_address: val.address.clone(),
                validator_index: i as i32,
                signature: Bytes::new(),
                extension: Bytes::new(),
                extension_signature: Bytes::new(),
            };
            let key = (height..height + 4)
                .map(key)
                .find(|k| k.verification_key().to_bytes() == val.pub_key.0)
                .unwrap();
            let signature = key.sign(&vote.sign_bytes("chain")).to_bytes();
            vote.signature = Bytes::copy_from_slice(&signature);
            vote.commit_sig()
        };
        let signatures = validator_set.validators().iter().enumerate();
        let commit = Commit {
            height,
            round: 0,
            block_id: block_id.clone(),
            signatures: signatures.map(sign).collect(),
        };
        last_block_id = block_id;
        blocks.push(LightBlock {
            signed_header: nibiru_bft_types::SignedHeader { header, commit },
            validator_set,
        });
    }
    blocks
}

/// A node with the blocks it was given. Asked heights are noted.
#[derive(Clone)]
pub(crate) struct Node {
    name: &'static str,
    blocks: Arc<Mutex<Vec<LightBlock>>>,
    asked: Arc<Mutex<Vec<i64>>>,
}

pub(crate) fn node(name: &'static str, blocks: Vec<LightBlock>) -> Node {
    Node {
        name,
        blocks: Arc::new(Mutex::new(blocks)),
        asked: Default::default(),
    }
}

impl Provider for Node {
    fn name(&self) -> &str {
        self.name
    }
    fn light_block(
        &self,
        height: Option<i64>,
    ) -> Result<LightBlock, ProviderError> {
        self.asked.lock().unwrap().push(height.unwrap_or(0));
        let blocks = self.blocks.lock().unwrap();
        let height = height.unwrap_or(blocks.len() as i64);
        let block = blocks.get(height as usize - 1).cloned();
        block.ok_or(ProviderError::HeightTooHigh)
    }
    fn consensus_params(
        &self,
        _: i64,
    ) -> Result<ConsensusParams, ProviderError> {
        Ok(ConsensusParams::default())
    }
}

pub(crate) fn client(trust: i64, nodes: &[&Node]) -> Result<Client, Error> {
    let options = Options {
        max_clock_drift: Duration::from_millis(100),
        max_block_lag: Duration::ZERO,
        ..Options::new(Duration::from_secs(1000))
    };
    let trusted = chain(trust, None).pop().unwrap();
    let trust = Trust {
        height: trust,
        hash: hash(&trusted),
    };
    let providers = nodes
        .iter()
        .map(|n| Box::new((*n).clone()) as Box<dyn Provider>)
        .collect();
    Client::new("chain", options, trust, providers)
}

#[test]
fn verifies_in_every_direction() {
    let blocks = chain(40, None);
    let (a, b) = (node("a", blocks.clone()), node("b", blocks.clone()));
    let mut client = client(20, &[&a, &b]).unwrap();
    // Up with steps in between, down over the hashes, then in the middle.
    for height in [40, 15, 30, 40] {
        let block = client.block(height, at(400)).unwrap();
        assert_eq!(block, blocks[height as usize - 1]);
    }
    let asked = a.asked.lock().unwrap().clone();
    assert!(asked.len() > 10 && asked[..2] == [20, 40], "{asked:?}");
    assert!(b.asked.lock().unwrap().contains(&40));

    let (state, commit) = client.state(30, 1, at(400)).unwrap();
    assert_eq!(state.last_block_id, commit.block_id);
    assert_eq!(state.next_validators, blocks[31].validator_set);
    let result = client.state(39, 1, at(400));
    assert!(matches!(
        result,
        Err(Error::Provider(ProviderError::HeightTooHigh))
    ));
}

#[test]
fn refuses_an_old_starting_point() {
    let nodes = node("a", chain(30, None));
    let mut client = client(20, &[&nodes, &nodes]).unwrap();
    for height in [30, 10] {
        let result = client.block(height, at(1200));
        assert!(
            matches!(
                result,
                Err(Error::Verify {
                    reason: VerifyError::Expired,
                    ..
                })
            ),
            "{height}"
        );
    }
}

#[test]
fn stops_when_two_nodes_prove_different_blocks() {
    // The same validators signed both chains from block 25.
    let (a, b) = (node("a", chain(40, None)), node("b", chain(40, Some(25))));
    let mut client = client(20, &[&a, &b]).unwrap();
    client.block(24, at(400)).unwrap();
    let result = client.block(40, at(400));
    assert!(matches!(result, Err(Error::Attack { height: 40, .. })));
    // It did not start to trust the block.
    assert!(client.block(40, at(400)).is_err());
    // The starting block has to be the same everywhere.
    let result = super::tests::client(30, &[&a, &b]);
    assert!(matches!(result, Err(Error::Disagreement(..))));
}

#[test]
fn drops_nodes_that_send_wrong_blocks() {
    let good = chain(40, None);
    let mut broken = good.clone();
    for block in &mut broken[20..39] {
        block.signed_header.commit.signatures[0].signature =
            Bytes::from_static(&[1; 64]);
        block.signed_header.commit.signatures[1].signature =
            Bytes::from_static(&[1; 64]);
    }
    // Bad in between, while its last block is right.
    let a = node("a", broken);
    let (b, c) = (node("b", good.clone()), node("c", good.clone()));
    let mut client1 = client(20, &[&a, &b, &c]).unwrap();
    assert_eq!(client1.block(40, at(400)).unwrap(), good[39]);
    assert_eq!((client1.primary.name(), client1.witnesses.len()), ("b", 1));

    // A witness with a block that nobody signed proves nothing.
    let mut unsigned = chain(40, Some(40));
    unsigned[39].signed_header.commit.signatures =
        good[38].signed_header.commit.signatures.clone();
    let liar = node("liar", unsigned);
    let mut client2 = client(20, &[&b, &liar, &c]).unwrap();
    assert_eq!(client2.block(40, at(400)).unwrap(), good[39]);
    assert_eq!(client2.witnesses.len(), 1);
    // Without another witness, nobody confirms the block.
    let mut client3 = client(20, &[&b, &liar]).unwrap();
    let result = client3.block(40, at(400));
    assert!(matches!(result, Err(Error::NoWitnesses)));
}

#[test]
fn waits_for_a_witness_that_is_behind() {
    let good = chain(40, None);
    let a = node("a", good.clone());
    let b = node("b", good[..35].to_vec());
    let mut waiting = client(20, &[&a, &b]).unwrap();
    let result = waiting.block(40, at(400));
    assert!(matches!(result, Err(Error::Unconfirmed(40))));

    let blocks = b.blocks.clone();
    let grow = std::thread::spawn(move || {
        std::thread::sleep(Duration::from_millis(50));
        *blocks.lock().unwrap() = good;
    });
    waiting.block(40, at(400)).unwrap();
    grow.join().unwrap();

    // The primary itself is behind: the other node takes over.
    let short = node("short", chain(25, None));
    let mut client = client(20, &[&short, &a, &b]).unwrap();
    client.block(40, at(400)).unwrap();
    assert_eq!((client.primary.name(), client.witnesses.len()), ("a", 2));
}
