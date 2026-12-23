//! The chain that simulated nodes agree on: genesis, blocks, execution and
//! signatures, with the real types.

use std::collections::BTreeMap;
use std::sync::Arc;

use ed25519_consensus::SigningKey;
use nibiru_bft_consensus::{ChainState, VoteSet};
use nibiru_bft_types::{
    merkle, results_hash, Address, Block, BlockId, Bytes, Commit,
    ConsensusParams, ExtendedCommit, Hash, PartSet, Proposal, PublicKey, State,
    Time, Validator, ValidatorSet, Version, Vote, VoteType, BLOCK_PROTOCOL,
};

use crate::net::Millis;
use crate::rng::Rng;

const CHAIN_ID: &str = "sim-1";
/// 2026-01-01T00:00:00Z.
const GENESIS_SECONDS: i64 = 1_767_225_600;
/// The first transaction of a block that the application refuses.
const REFUSED: &[u8] = b"refuse this block";

pub struct Key {
    signing: SigningKey,
    pub public: PublicKey,
}

impl Key {
    fn new(index: usize) -> Self {
        let mut seed = [7; 32];
        seed[0] = index as u8;
        let signing = SigningKey::from(seed);
        let public = PublicKey(signing.verification_key().to_bytes());
        Self { signing, public }
    }

    pub fn address(&self) -> Address {
        Bytes::copy_from_slice(&self.public.address())
    }

    fn sign(&self, message: &[u8]) -> Bytes {
        Bytes::copy_from_slice(&self.signing.sign(message).to_bytes())
    }

    /// Signs the vote and, if it has one, its extension.
    pub fn sign_vote(&self, vote: &mut Vote) {
        vote.signature = self.sign(&vote.sign_bytes(CHAIN_ID));
        if !vote.extension.is_empty() {
            vote.extension_signature =
                self.sign(&vote.extension_sign_bytes(CHAIN_ID));
        }
    }

    pub fn sign_proposal(&self, proposal: &mut Proposal) {
        proposal.signature = self.sign(&proposal.sign_bytes(CHAIN_ID));
    }
}

/// The full state after a block, as one node has it.
#[derive(Clone)]
pub struct Chain {
    pub state: State,
    last_header_app_hash: Option<Hash>,
}

/// The application's committed state: its hash after each height.
#[derive(Clone)]
pub struct App {
    hashes: Vec<Hash>,
    /// Validators whose power changes with the height. Faulty validators keep
    /// theirs, and the others never fall below their first power, so the
    /// faulty share only shrinks.
    changing: Arc<Vec<Validator>>,
}

/// The answer to `FinalizeBlock`.
#[derive(Clone)]
pub struct Response {
    pub height: i64,
    app_hash: Hash,
    updates: Vec<Validator>,
}

impl App {
    pub fn height(&self) -> i64 {
        self.hashes.len() as i64
    }

    pub fn hash(&self) -> Hash {
        self.hashes.last().cloned().unwrap_or_default()
    }

    /// Runs the block after the last committed one, without keeping anything.
    pub fn finalize(
        &self,
        height: i64,
        id: &BlockId,
    ) -> Result<Response, String> {
        if height != self.height() + 1 {
            return Err(format!(
                "application at {} got block {height}",
                self.height()
            ));
        }
        let mut updates = Vec::new();
        if let Some(validator) = self
            .changing
            .get(height as usize % (self.changing.len() + 1))
        {
            let mut changed = validator.clone();
            changed.voting_power += height % 5;
            updates.push(changed);
        }
        let app_hash =
            merkle::sha256(&[&self.hash()[..], &id.hash[..]].concat());
        Ok(Response {
            height,
            app_hash: Bytes::copy_from_slice(&app_hash),
            updates,
        })
    }

    pub fn commit(&mut self, response: &Response) {
        self.hashes.push(response.app_hash.clone());
    }

    /// Goes back up to three heights, like a database that does not sync every
    /// commit.
    pub fn lose_commits(&mut self, rng: &mut Rng) {
        let kept = self.hashes.len().saturating_sub(rng.index(4));
        self.hashes.truncate(kept);
    }
}

/// Keys in the order of `powers`, and the state before the first block.
pub fn genesis(
    powers: &[i64],
    faulty: &[usize],
    extensions_from: i64,
) -> (Vec<Key>, Chain, App) {
    let keys: Vec<Key> = (0..powers.len()).map(Key::new).collect();
    let all: Vec<Validator> = keys
        .iter()
        .zip(powers)
        .map(|(key, &power)| Validator::new(key.public, power))
        .collect();
    let changing = (0..all.len())
        .filter(|i| !faulty.contains(i))
        .map(|i| all[i].clone())
        .collect();
    let validators =
        ValidatorSet::new(all).expect("scenario powers are positive");
    let mut next_validators = validators.clone();
    next_validators.increment_proposer_priority(1);
    let consensus_params = ConsensusParams {
        vote_extensions_enable_height: extensions_from,
        ..Default::default()
    };
    let state = State {
        version: Version {
            block: BLOCK_PROTOCOL,
            app: 0,
        },
        software: String::new(),
        chain_id: CHAIN_ID.into(),
        initial_height: 1,
        last_block_height: 0,
        last_block_id: BlockId::default(),
        last_block_time: time(0),
        next_validators,
        validators,
        last_validators: ValidatorSet::default(),
        last_height_validators_changed: 1,
        consensus_params,
        last_height_consensus_params_changed: 1,
        last_results_hash: Hash::new(),
        app_hash: Hash::new(),
        next_block_commit_wait_millis: None,
    };
    let app = App {
        hashes: Vec::new(),
        changing: Arc::new(changing),
    };
    (
        keys,
        Chain {
            state,
            last_header_app_hash: None,
        },
        app,
    )
}

pub fn time(at: Millis) -> Time {
    Time::from_unix_nanos((GENESIS_SECONDS * 1_000 + at as i64) * 1_000_000)
}

/// What the application puts in a precommit for this height.
pub fn extension(height: i64) -> Bytes {
    Bytes::from(format!("extension {height}"))
}

impl Chain {
    /// The height after the last block.
    pub fn height(&self) -> i64 {
        self.state.last_block_height + 1
    }

    /// What the state machine needs to decide the next height.
    pub fn view(&self) -> ChainState {
        let state = &self.state;
        ChainState {
            chain_id: state.chain_id.clone(),
            initial_height: state.initial_height,
            last_block_height: state.last_block_height,
            validators: state.validators.clone(),
            last_validators: state.last_validators.clone(),
            app_hash: state.app_hash.clone(),
            last_header_app_hash: self.last_header_app_hash.clone(),
            next_block_commit_wait: None,
            max_block_bytes: state.consensus_params.block.max_bytes,
            vote_extensions_enable_height: state
                .consensus_params
                .vote_extensions_enable_height,
        }
    }

    pub fn extensions_on(&self) -> bool {
        self.state
            .consensus_params
            .vote_extensions_enabled(self.height())
    }

    /// Builds a block for the next height. A `bad` one must not be accepted.
    pub fn build(
        &self,
        last_commit: Option<&ExtendedCommit>,
        proposer: &Key,
        rng: &mut Rng,
        bad: bool,
    ) -> Result<(BlockId, Arc<PartSet>), String> {
        // One block in ten has several parts.
        let size = if rng.chance(100) { 150_000 } else { 8 };
        let mut txs =
            vec![Bytes::from(rng.next_u64().to_le_bytes().repeat(size / 8))];
        let wrong_app_hash = bad && rng.chance(500);
        if bad && !wrong_app_hash {
            txs[0] = Bytes::from_static(REFUSED);
        }
        let last_commit =
            last_commit.map_or_else(Commit::default, ExtendedCommit::to_commit);
        let mut block = self
            .state
            .make_block(
                self.height(),
                txs,
                last_commit,
                Vec::new(),
                proposer.address(),
            )
            .map_err(|e| e.to_string())?;
        if wrong_app_hash {
            block.header.app_hash = Bytes::from_static(b"wrong");
        }
        let parts = block.part_set();
        Ok((block_id(&block, &parts), Arc::new(parts)))
    }

    /// Block validation and the application's `ProcessProposal`.
    pub fn accepts(&self, block: &Block) -> bool {
        let state = &self.state;
        let proposer = block.header.proposer_address.clone();
        let commit_ok = if self.height() == state.initial_height {
            block.last_commit.signatures.is_empty()
        } else {
            let (id, height) = (&state.last_block_id, state.last_block_height);
            state
                .last_validators
                .verify_commit(CHAIN_ID, id, height, &block.last_commit)
                .is_ok()
        };
        let expected = state.make_block(
            self.height(),
            block.txs.clone(),
            block.last_commit.clone(),
            Vec::new(),
            proposer.clone(),
        );
        commit_ok
            && state.validators.get_by_address(&proposer).is_some()
            && expected.as_ref() == Ok(block)
            && block.txs.first().is_none_or(|tx| tx != REFUSED)
    }

    /// The state after the block, as `updateState` in bft/state/execution.go.
    pub fn apply(
        &self,
        block: &Block,
        id: &BlockId,
        done: &Response,
    ) -> Result<Self, String> {
        let old = &self.state;
        if done.height != self.height() {
            return Err(format!(
                "response for {} applied to {}",
                done.height,
                self.height()
            ));
        }
        let mut next_validators = old.next_validators.clone();
        next_validators
            .update(done.updates.clone())
            .map_err(|e| e.to_string())?;
        next_validators.increment_proposer_priority(1);
        let state = State {
            last_block_height: done.height,
            last_block_id: id.clone(),
            last_block_time: block.header.time,
            last_validators: old.validators.clone(),
            validators: old.next_validators.clone(),
            next_validators,
            last_results_hash: results_hash(&[]),
            app_hash: done.app_hash.clone(),
            ..old.clone()
        };
        Ok(Self {
            state,
            last_header_app_hash: Some(block.header.app_hash.clone()),
        })
    }

    /// Checks a decision without using the vote set that made it: more than
    /// two thirds of the power signed precommits for this block.
    pub fn decides(&self, commit: &ExtendedCommit, id: &BlockId) -> bool {
        let validators = &self.state.validators;
        if commit.height != self.height()
            || commit.block_id != *id
            || commit.signatures.len() != validators.len()
        {
            return false;
        }
        let power: i64 = votes(commit)
            .filter(|vote| vote.block_id == *id)
            .filter_map(|vote| {
                let validator = validators.get(vote.validator_index)?;
                let signed = vote.verify(CHAIN_ID, &validator.pub_key).is_ok()
                    && (!self.extensions_on()
                        || vote
                            .verify_extension(CHAIN_ID, &validator.pub_key)
                            .is_ok());
                signed.then_some(validator.voting_power)
            })
            .sum();
        power * 3 > validators.total_voting_power() * 2
    }

    /// The block, or nil, that more than two thirds of these votes are for.
    /// The votes must share a round and type.
    pub fn majority<'v>(
        &self,
        votes: impl Iterator<Item = &'v Arc<Vote>>,
    ) -> Option<BlockId> {
        let validators = &self.state.validators;
        let mut powers = BTreeMap::new();
        for vote in votes {
            let power = validators.get(vote.validator_index)?.voting_power;
            *powers.entry(&vote.block_id).or_insert(0) += power;
        }
        let needed = validators.total_voting_power() * 2;
        powers
            .into_iter()
            .find(|(_, power)| power * 3 > needed)
            .map(|(id, _)| id.clone())
    }

    /// Rebuilds the last commit from the store, as a node does when it starts.
    pub fn last_commit(&self, seen: &ExtendedCommit) -> Result<VoteSet, String> {
        let state = &self.state;
        let extensions =
            state.consensus_params.vote_extensions_enabled(seen.height);
        let validators = Arc::new(state.last_validators.clone());
        VoteSet::from_commit(CHAIN_ID, seen, validators, extensions)
    }

    /// `None` when the key is not a validator at this height.
    pub fn unsigned_vote(
        &self,
        key: &Key,
        vote_type: VoteType,
        round: i32,
        block_id: BlockId,
        timestamp: Time,
    ) -> Option<Vote> {
        let (index, _) = self.state.validators.get_by_address(&key.address())?;
        Some(Vote {
            vote_type,
            height: self.height(),
            round,
            block_id,
            timestamp,
            validator_address: key.address(),
            validator_index: index as i32,
            signature: Bytes::new(),
            extension: Bytes::new(),
            extension_signature: Bytes::new(),
        })
    }
}

/// The block in a complete part set.
pub fn decode(parts: &PartSet) -> Result<Block, String> {
    let data = parts.assemble().ok_or("the part set is incomplete")?;
    Block::decode(data).map_err(|e| e.to_string())
}

pub fn block_id(block: &Block, parts: &PartSet) -> BlockId {
    BlockId {
        hash: block.hash(),
        parts: parts.header().clone(),
    }
}

pub fn votes(commit: &ExtendedCommit) -> impl Iterator<Item = Vote> + '_ {
    (0..commit.signatures.len()).filter_map(|i| commit.vote(i))
}

#[cfg(test)]
mod tests {
    use nibiru_bft_types::ExtendedCommitSig;

    use super::*;

    fn commit(
        chain: &Chain,
        keys: &[Key],
        id: &BlockId,
        signers: usize,
    ) -> ExtendedCommit {
        let mut signatures = vec![ExtendedCommitSig::default(); keys.len()];
        for key in &keys[..signers] {
            let mut vote = chain
                .unsigned_vote(
                    key,
                    VoteType::Precommit,
                    0,
                    id.clone(),
                    time(1_000),
                )
                .expect("every key is a validator");
            key.sign_vote(&mut vote);
            signatures[vote.validator_index as usize] =
                vote.extended_commit_sig();
        }
        ExtendedCommit {
            height: chain.height(),
            round: 0,
            block_id: id.clone(),
            signatures,
        }
    }

    #[test]
    fn good_blocks_chain_and_bad_blocks_are_refused() {
        let mut rng = Rng::new(1);
        let (keys, mut chain, mut app) = genesis(&[4, 3, 2, 5], &[0], 0);
        let mut last: Option<ExtendedCommit> = None;
        for height in 1..20 {
            let (_, bad) = chain
                .build(last.as_ref(), &keys[0], &mut rng, true)
                .unwrap();
            assert!(!chain.accepts(&decode(&bad).unwrap()), "height {height}");
            let (id, parts) = chain
                .build(last.as_ref(), &keys[1], &mut rng, false)
                .unwrap();
            let block = decode(&parts).unwrap();
            assert!(chain.accepts(&block), "height {height}");
            let seen = commit(&chain, &keys, &id, 4);
            assert!(chain.decides(&seen, &id));
            let done = app.finalize(height, &id).unwrap();
            app.commit(&done);
            chain = chain.apply(&block, &id, &done).unwrap();
            assert!(!chain.accepts(&block), "an old block at height {height}");
            last = Some(seen);
        }
    }

    #[test]
    fn exactly_two_thirds_does_not_decide() {
        let (keys, chain, _) = genesis(&[1, 1, 1], &[], 0);
        let (id, _) = chain
            .build(None, &keys[0], &mut Rng::new(1), false)
            .unwrap();
        assert!(!chain.decides(&commit(&chain, &keys, &id, 2), &id));
        assert!(chain.decides(&commit(&chain, &keys, &id, 3), &id));
    }

    #[test]
    fn a_forged_signature_does_not_count() {
        let (keys, chain, _) = genesis(&[1, 1, 1, 1], &[], 0);
        let (id, _) = chain
            .build(None, &keys[0], &mut Rng::new(1), false)
            .unwrap();
        let mut seen = commit(&chain, &keys, &id, 3);
        assert!(chain.decides(&seen, &id));
        let signed = seen
            .signatures
            .iter_mut()
            .find(|s| !s.sig.signature.is_empty())
            .unwrap();
        signed.sig.signature = Bytes::from_static(&[1; 64]);
        assert!(!chain.decides(&seen, &id));
    }
}
