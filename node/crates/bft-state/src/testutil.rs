//! A chain of blocks signed by throwaway keys.

use ed25519_consensus::SigningKey;
use nibiru_bft_types::proto::abci::{
    ExecTxResult, ResponseFinalizeBlock, ValidatorUpdate,
};
use nibiru_bft_types::proto::types as pb;
use nibiru_bft_types::*;

use crate::{genesis_state, init_chain_state, next_state};

pub struct Chain {
    keys: Vec<SigningKey>,
    pub state: State,
    pub last_commit: Commit,
}

/// A block with everything that is saved with it.
pub struct Made {
    pub block: Block,
    pub id: BlockId,
    pub parts: PartSet,
    pub seen: ExtendedCommit,
    pub results: ResponseFinalizeBlock,
}

impl Chain {
    pub fn new(initial_height: i64) -> Self {
        let keys: Vec<_> =
            (1..=4u8).map(|i| SigningKey::from([i; 32])).collect();
        let validators = keys.iter().map(|k| {
            Validator::new(PublicKey(k.verification_key().to_bytes()), 10)
        });
        let genesis = genesis_state(
            "chain".into(),
            Time::new(1_700_000_000, 0).unwrap(),
            initial_height,
            ConsensusParams::default(),
            ValidatorSet::new(validators.collect()).unwrap(),
            Bytes::from_static(b"genesis app hash"),
        );
        let state = init_chain_state(genesis, &Default::default()).unwrap();
        Self {
            keys,
            state,
            last_commit: Commit::default(),
        }
    }

    pub fn height(&self) -> i64 {
        match self.state.last_block_height {
            0 => self.state.initial_height,
            last => last + 1,
        }
    }

    /// The next valid block.
    pub fn propose(&self) -> Block {
        let proposer = self.state.validators.proposer().unwrap().address.clone();
        let height = self.height();
        // More than one part at height 3 and its multiples.
        let size = if height % 3 == 0 { 100_000 } else { 10 };
        let txs = vec![Bytes::from(vec![height as u8; size])];
        self.state
            .make_block(height, txs, self.last_commit.clone(), vec![], proposer)
            .unwrap()
    }

    /// Precommits by every validator, one second after the block.
    pub fn commit(&self, block: &Block, id: &BlockId) -> Commit {
        let height = block.header.height;
        let signatures =
            self.state.validators.validators().iter().enumerate().map(
                |(i, val)| {
                    let mut vote = Vote {
                        vote_type: VoteType::Precommit,
                        height,
                        round: 0,
                        block_id: id.clone(),
                        timestamp: Time::new(
                            block.header.time.seconds() + 1,
                            i as i32,
                        )
                        .unwrap(),
                        validator_address: val.address.clone(),
                        validator_index: i as i32,
                        signature: Bytes::new(),
                        extension: Bytes::new(),
                        extension_signature: Bytes::new(),
                    };
                    let key = |k: &&SigningKey| {
                        k.verification_key().to_bytes() == val.pub_key.0
                    };
                    let key = self.keys.iter().find(key).unwrap();
                    let signature = key
                        .sign(&vote.sign_bytes(&self.state.chain_id))
                        .to_bytes();
                    vote.signature = Bytes::copy_from_slice(&signature);
                    vote.commit_sig()
                },
            );
        Commit {
            height,
            round: 0,
            block_id: id.clone(),
            signatures: signatures.collect(),
        }
    }

    /// Makes the next block and moves the state past it. `power` is a new
    /// voting power for the first key.
    pub fn next(
        &mut self,
        power: Option<i64>,
        params: Option<pb::ConsensusParams>,
    ) -> Made {
        let block = self.propose();
        let parts = block.part_set();
        let id = BlockId {
            hash: block.hash(),
            parts: parts.header().clone(),
        };
        let commit = self.commit(&block, &id);
        let key = PublicKey(self.keys[0].verification_key().to_bytes());
        let results = ResponseFinalizeBlock {
            tx_results: vec![ExecTxResult {
                gas_used: self.height(),
                ..Default::default()
            }],
            validator_updates: power
                .map(|power| ValidatorUpdate {
                    pub_key: Some((&key).into()),
                    power,
                })
                .into_iter()
                .collect(),
            consensus_param_updates: params,
            app_hash: Bytes::from(format!("app hash {}", self.height())),
            ..Default::default()
        };
        self.state =
            next_state(&self.state, id.clone(), &block.header, 1, &results)
                .unwrap();
        self.last_commit = commit.clone();
        Made {
            block,
            id,
            parts,
            seen: commit.into(),
            results,
        }
    }
}
