//! Port of `bft/types/vote_set.go` and `bft/consensus/types/height_vote_set.go`.

use std::collections::BTreeMap;
use std::result::Result;
use std::sync::Arc;

use nibiru_bft_types::*;

use crate::PeerId;

/// Bounds the memory that peers can use while a height lasts.
const MAX_PEER_CLAIMS: usize = 1000;

#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
pub enum VoteError {
    #[error("wrong height, round or type")]
    UnexpectedStep,
    #[error("no validator with index {0}")]
    InvalidIndex(i32),
    #[error("address does not match validator index {0}")]
    InvalidAddress(i32),
    #[error("invalid signature")]
    InvalidSignature,
    #[error("same vote with another signature")]
    NonDeterministicSignature,
    #[error("vote extension present but not enabled")]
    UnexpectedExtension,
    /// `added` is true when a peer claimed +2/3 for the new vote's block.
    #[error("conflicting votes from validator {}", new.validator_index)]
    Conflicting {
        existing: Arc<Vote>,
        new: Arc<Vote>,
        added: bool,
    },
    #[error("peer sent votes for more than two rounds ahead of ours")]
    UnwantedRound,
}

pub(crate) fn has_extension(vote: &Vote) -> bool {
    !vote.extension.is_empty() || !vote.extension_signature.is_empty()
}

/// Signatures collected from validators for one height, round and type.
///
/// `votes` holds the vote to share for each validator: the first one seen, or
/// the one for the block that reached +2/3. `by_block` tracks a block once a
/// validator's first vote is for it or a peer claims +2/3 for it, so
/// conflicting votes cannot grow it without bound.
#[derive(Clone, Debug)]
pub struct VoteSet {
    chain_id: String,
    height: i64,
    round: i32,
    kind: VoteType,
    extensions: bool,
    validators: Arc<ValidatorSet>,
    votes: Vec<Option<Arc<Vote>>>,
    sum: i64,
    maj23: Option<BlockId>,
    by_block: BTreeMap<BlockId, BlockVotes>,
    peer_maj23s: BTreeMap<PeerId, BlockId>,
}

#[derive(Clone, Debug)]
struct BlockVotes {
    peer_maj23: bool,
    votes: Vec<Option<Arc<Vote>>>,
    sum: i64,
}

impl BlockVotes {
    fn new(peer_maj23: bool, size: usize) -> Self {
        BlockVotes {
            peer_maj23,
            votes: vec![None; size],
            sum: 0,
        }
    }
}

impl VoteSet {
    /// With `extensions`, precommits for a block must carry a signed extension.
    pub fn new(
        chain_id: &str,
        height: i64,
        round: i32,
        kind: VoteType,
        validators: Arc<ValidatorSet>,
        extensions: bool,
    ) -> Self {
        VoteSet {
            chain_id: chain_id.to_owned(),
            height,
            round,
            kind,
            extensions,
            votes: vec![None; validators.len()],
            validators,
            sum: 0,
            maj23: None,
            by_block: BTreeMap::new(),
            peer_maj23s: BTreeMap::new(),
        }
    }

    /// The precommits of a stored commit, checked again. Fails on a vote that
    /// does not verify and without a +2/3 majority. With `extensions`, `commit`
    /// must be the extended commit; otherwise a seen commit does.
    pub fn from_commit(
        chain_id: &str,
        commit: &ExtendedCommit,
        validators: Arc<ValidatorSet>,
        extensions: bool,
    ) -> Result<Self, String> {
        let (height, round) = (commit.height, commit.round);
        let mut set = Self::new(
            chain_id,
            height,
            round,
            VoteType::Precommit,
            validators,
            extensions,
        );
        for i in 0..commit.signatures.len() {
            if let Some(vote) = commit.vote(i) {
                set.add(Arc::new(vote))
                    .map_err(|e| format!("commit {height}, vote {i}: {e}"))?;
            }
        }
        if set.maj23.is_none() {
            return Err(format!("commit {height} has no +2/3 majority"));
        }
        Ok(set)
    }

    pub fn height(&self) -> i64 {
        self.height
    }
    pub fn round(&self) -> i32 {
        self.round
    }
    pub fn vote_type(&self) -> VoteType {
        self.kind
    }
    /// One entry per validator, `None` where no vote was seen.
    pub fn votes(&self) -> &[Option<Arc<Vote>>] {
        &self.votes
    }
    /// The votes for one block, if that block is tracked.
    pub fn votes_for(&self, id: &BlockId) -> Option<&[Option<Arc<Vote>>]> {
        self.by_block.get(id).map(|b| b.votes.as_slice())
    }
    /// The first block, or nil, to get +2/3.
    pub fn maj23(&self) -> Option<&BlockId> {
        self.maj23.as_ref()
    }
    pub fn has_two_thirds_any(&self) -> bool {
        self.sum > self.validators.total_voting_power() * 2 / 3
    }
    pub fn has_all(&self) -> bool {
        self.sum == self.validators.total_voting_power()
    }

    /// `Ok(false)` means a duplicate.
    pub fn add(&mut self, vote: Arc<Vote>) -> Result<bool, VoteError> {
        let index = vote.validator_index;
        if (vote.height, vote.round, vote.vote_type)
            != (self.height, self.round, self.kind)
        {
            return Err(VoteError::UnexpectedStep);
        }
        let validators = self.validators.clone();
        let validator = validators
            .get(index)
            .ok_or(VoteError::InvalidIndex(index))?;
        let i = index as usize;
        if validator.address != vote.validator_address {
            return Err(VoteError::InvalidAddress(index));
        }

        let known = [
            Some(&self.votes),
            self.by_block.get(&vote.block_id).map(|b| &b.votes),
        ]
        .into_iter()
        .flatten()
        .filter_map(|votes| votes[i].as_ref())
        .find(|v| v.block_id == vote.block_id);
        if let Some(known) = known {
            return if known.signature == vote.signature {
                Ok(false)
            } else {
                Err(VoteError::NonDeterministicSignature)
            };
        }

        if vote.verify(&self.chain_id, &validator.pub_key).is_err() {
            return Err(VoteError::InvalidSignature);
        }
        if !self.extensions {
            if has_extension(&vote) {
                return Err(VoteError::UnexpectedExtension);
            }
        } else if vote
            .verify_extension(&self.chain_id, &validator.pub_key)
            .is_err()
        {
            return Err(VoteError::InvalidSignature);
        }

        self.add_verified(i, vote, validator.voting_power)
    }

    fn add_verified(
        &mut self,
        i: usize,
        vote: Arc<Vote>,
        power: i64,
    ) -> Result<bool, VoteError> {
        let existing = self.votes[i].clone();
        if existing.is_none() {
            self.sum += power;
        }
        if existing.is_none() || self.maj23.as_ref() == Some(&vote.block_id) {
            self.votes[i] = Some(vote.clone());
        }

        let size = self.votes.len();
        let tracked = match self.by_block.get_mut(&vote.block_id) {
            Some(tracked) if existing.is_none() || tracked.peer_maj23 => tracked,
            None if existing.is_none() => self
                .by_block
                .entry(vote.block_id.clone())
                .or_insert_with(|| BlockVotes::new(false, size)),
            _ => {
                let existing = existing.expect("both arms above cover None");
                return Err(VoteError::Conflicting {
                    existing,
                    new: vote,
                    added: false,
                });
            }
        };
        tracked.votes[i] = Some(vote.clone());
        tracked.sum += power;

        let quorum = self.validators.total_voting_power() * 2 / 3 + 1;
        if self.maj23.is_none() && tracked.sum >= quorum {
            self.maj23 = Some(vote.block_id.clone());
            for (shared, v) in self.votes.iter_mut().zip(&tracked.votes) {
                if v.is_some() {
                    shared.clone_from(v);
                }
            }
        }
        match existing {
            Some(existing) => Err(VoteError::Conflicting {
                existing,
                new: vote,
                added: true,
            }),
            None => Ok(true),
        }
    }

    /// Records that `peer` claims +2/3 for `id`. Returns false if it claimed
    /// another block before.
    pub fn set_peer_maj23(&mut self, peer: PeerId, id: BlockId) -> bool {
        if let Some(claimed) = self.peer_maj23s.get(&peer) {
            return *claimed == id;
        }
        if self.peer_maj23s.len() < MAX_PEER_CLAIMS {
            let size = self.votes.len();
            self.by_block
                .entry(id.clone())
                .or_insert_with(|| BlockVotes::new(true, size));
            self.peer_maj23s.insert(peer, id.clone());
        }
        if let Some(tracked) = self.by_block.get_mut(&id) {
            tracked.peer_maj23 = true;
        }
        true
    }

    /// Whether [`Self::set_peer_maj23`] would change anything.
    pub fn is_new_claim(&self, peer: &PeerId, id: &BlockId) -> bool {
        !self.peer_maj23s.contains_key(peer)
            && (self.peer_maj23s.len() < MAX_PEER_CLAIMS
                || self.by_block.get(id).is_some_and(|b| !b.peer_maj23))
    }

    /// The precommits for the block with +2/3 and for nil. `None` without a
    /// +2/3 majority.
    pub fn make_extended_commit(&self) -> Option<ExtendedCommit> {
        let id = self.maj23.clone()?;
        let signatures = self
            .votes
            .iter()
            .map(|v| match v {
                Some(v) if v.block_id == id || v.block_id.is_zero() => {
                    v.extended_commit_sig()
                }
                _ => ExtendedCommitSig::default(),
            })
            .collect();
        Some(ExtendedCommit {
            height: self.height,
            round: self.round,
            block_id: id,
            signatures,
        })
    }
}

/// Vote sets for every round of one height up to the next round, plus at most
/// two later rounds per peer, so that a peer ahead of us can show us a commit.
#[derive(Clone, Debug)]
pub struct HeightVoteSet {
    chain_id: String,
    height: i64,
    extensions: bool,
    validators: Arc<ValidatorSet>,
    round: i32,
    rounds: BTreeMap<i32, RoundVotes>,
    catchup: BTreeMap<Option<PeerId>, u8>,
}

#[derive(Clone, Debug)]
pub struct RoundVotes {
    pub prevotes: VoteSet,
    pub precommits: VoteSet,
}

impl HeightVoteSet {
    pub fn new(
        chain_id: &str,
        height: i64,
        validators: Arc<ValidatorSet>,
        extensions: bool,
    ) -> Self {
        let mut set = HeightVoteSet {
            chain_id: chain_id.to_owned(),
            height,
            extensions,
            validators,
            round: 0,
            rounds: BTreeMap::new(),
            catchup: BTreeMap::new(),
        };
        set.add_round(0);
        set
    }

    fn add_round(&mut self, round: i32) {
        let new = |kind| {
            let validators = self.validators.clone();
            VoteSet::new(
                &self.chain_id,
                self.height,
                round,
                kind,
                validators,
                self.extensions,
            )
        };
        let votes = RoundVotes {
            prevotes: new(VoteType::Prevote),
            precommits: new(VoteType::Precommit),
        };
        self.rounds.entry(round).or_insert(votes);
    }

    /// Track every round up to `round`. Never goes back.
    pub fn set_round(&mut self, round: i32) {
        for r in self.round..=round {
            self.add_round(r);
        }
        self.round = self.round.max(round);
    }

    /// `Ok(false)` means a duplicate. `from` is `None` for our own votes.
    pub fn add(
        &mut self,
        vote: Arc<Vote>,
        from: &Option<PeerId>,
    ) -> Result<bool, VoteError> {
        let (round, kind) = (vote.round, vote.vote_type);
        if !self.rounds.contains_key(&round) {
            let used = self.catchup.entry(from.clone()).or_default();
            if *used == 2 {
                return Err(VoteError::UnwantedRound);
            }
            *used += 1;
            self.add_round(round);
        }
        self.get_mut(round, kind).expect("added above").add(vote)
    }

    /// The highest round tracked for us, which excludes peers' later rounds.
    pub fn round(&self) -> i32 {
        self.round
    }
    pub fn prevotes(&self, round: i32) -> Option<&VoteSet> {
        self.rounds.get(&round).map(|r| &r.prevotes)
    }
    pub fn precommits(&self, round: i32) -> Option<&VoteSet> {
        self.rounds.get(&round).map(|r| &r.precommits)
    }

    pub fn get_mut(
        &mut self,
        round: i32,
        kind: VoteType,
    ) -> Option<&mut VoteSet> {
        self.rounds.get_mut(&round).map(|r| match kind {
            VoteType::Prevote => &mut r.prevotes,
            VoteType::Precommit => &mut r.precommits,
        })
    }

    pub fn take_precommits(&mut self, round: i32) -> Option<VoteSet> {
        self.rounds.remove(&round).map(|r| r.precommits)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::{Key, CHAIN};

    fn keys(n: u8) -> (Vec<Key>, Arc<ValidatorSet>) {
        let (keys, validators) = Key::set(n);
        (keys, Arc::new(validators))
    }

    fn id(hash: u8, total: u32, parts: u8) -> BlockId {
        BlockId {
            hash: vec![hash; 32].into(),
            parts: PartSetHeader {
                total,
                hash: vec![parts; 32].into(),
            },
        }
    }

    fn vote(keys: &[Key], i: usize, kind: VoteType, id: &BlockId) -> Arc<Vote> {
        Arc::new(keys[i].vote(kind, 1, 0, id, false))
    }

    fn set(validators: &Arc<ValidatorSet>, kind: VoteType) -> VoteSet {
        VoteSet::new(CHAIN, 1, 0, kind, validators.clone(), false)
    }

    use VoteType::{Precommit, Prevote};

    /// TestVoteSet_AddVote_Bad and the checks around it.
    #[test]
    fn refuses_bad_votes() {
        let (keys, vals) = keys(10);
        let good = vote(&keys, 1, Prevote, &BlockId::default());
        let cases: [(VoteError, fn(&mut Vote)); 9] = [
            (VoteError::UnexpectedStep, |v| v.height = 2),
            (VoteError::UnexpectedStep, |v| v.round = 1),
            (VoteError::UnexpectedStep, |v| v.vote_type = Precommit),
            (VoteError::InvalidIndex(-1), |v| v.validator_index = -1),
            (VoteError::InvalidIndex(10), |v| v.validator_index = 10),
            (VoteError::InvalidAddress(2), |v| v.validator_index = 2),
            (VoteError::InvalidAddress(1), |v| {
                v.validator_address = Bytes::new()
            }),
            (VoteError::InvalidSignature, |v| v.timestamp = Time::ZERO),
            (VoteError::UnexpectedExtension, |v| {
                v.extension = vec![1].into()
            }),
        ];
        let mut votes = set(&vals, Prevote);
        for (want, spoil) in cases {
            let mut bad = (*good).clone();
            spoil(&mut bad);
            assert_eq!(votes.add(Arc::new(bad)), Err(want));
        }
        assert_eq!(votes.add(good.clone()), Ok(true));
        assert_eq!(votes.add(good.clone()), Ok(false));
        let resigned = Vote {
            signature: vec![9; 64].into(),
            ..(*good).clone()
        };
        assert_eq!(
            votes.add(Arc::new(resigned)),
            Err(VoteError::NonDeterministicSignature)
        );
    }

    /// TestVoteSet_2_3MajorityRedux: only equal hash, total and parts count.
    #[test]
    fn majority_needs_the_whole_block_id() {
        let (keys, vals) = keys(100);
        let block = id(1, 123, 2);
        let mut votes = set(&vals, Prevote);
        for i in 0..66 {
            votes.add(vote(&keys, i, Prevote, &block)).unwrap();
        }
        assert!(!votes.has_two_thirds_any());
        let others = [
            BlockId::default(),
            id(1, 123, 3),
            id(1, 124, 2),
            id(9, 123, 2),
        ];
        for (i, other) in (66..).zip(others) {
            votes.add(vote(&keys, i, Prevote, &other)).unwrap();
            assert_eq!(votes.maj23(), None);
            assert!(votes.has_two_thirds_any());
        }
        votes.add(vote(&keys, 70, Prevote, &block)).unwrap();
        assert_eq!(votes.maj23(), Some(&block));
        assert!(!votes.has_all());
    }

    /// TestVoteSet_Conflicts.
    #[test]
    fn conflicting_votes_count_only_where_a_peer_claims_a_majority() {
        let (keys, vals) = keys(4);
        let (b1, b2) = (id(1, 1, 1), id(2, 1, 2));
        let mut votes = set(&vals, Prevote);
        let add = |votes: &mut VoteSet, i, id: &BlockId| match votes
            .add(vote(&keys, i, Prevote, id))
        {
            Err(VoteError::Conflicting { added, .. }) => (added, true),
            other => (other.unwrap(), false),
        };
        assert_eq!(add(&mut votes, 0, &BlockId::default()), (true, false));
        assert_eq!(add(&mut votes, 0, &b1), (false, true));
        assert!(votes.set_peer_maj23("a".into(), b1.clone()));
        assert!(votes.set_peer_maj23("a".into(), b1.clone()));
        assert_eq!(add(&mut votes, 0, &b1), (true, true));
        assert!(!votes.set_peer_maj23("a".into(), b2.clone()));
        assert_eq!(add(&mut votes, 0, &b2), (false, true));
        assert_eq!(add(&mut votes, 1, &b1), (true, false));
        assert!(!votes.has_two_thirds_any());
        assert_eq!(add(&mut votes, 2, &b2), (true, false));
        assert!(votes.has_two_thirds_any());
        assert_eq!(votes.maj23(), None);
        assert!(votes.set_peer_maj23("b".into(), b1.clone()));
        assert_eq!(add(&mut votes, 2, &b1), (true, true));
        assert_eq!(votes.maj23(), Some(&b1));
        // The shared votes switch to the block that won.
        assert!(votes.votes()[..3]
            .iter()
            .flatten()
            .all(|v| v.block_id == b1));
    }

    #[test]
    fn peer_claims_are_capped() {
        let (keys, vals) = keys(4);
        let mut votes = set(&vals, Prevote);
        for i in 0..MAX_PEER_CLAIMS + 5 {
            assert!(
                votes.set_peer_maj23(format!("peer{i}"), id(1, i as u32 + 1, 1))
            );
        }
        assert_eq!(votes.peer_maj23s.len(), MAX_PEER_CLAIMS);
        assert_eq!(votes.by_block.len(), MAX_PEER_CLAIMS);
        // A claim for a block with votes still counts.
        let b = id(2, 1, 1);
        votes.add(vote(&keys, 0, Prevote, &b)).unwrap();
        let late = "late".to_string();
        assert!(votes.is_new_claim(&late, &b));
        votes.set_peer_maj23(late.clone(), b.clone());
        assert!(votes.by_block[&b].peer_maj23);
        // There is no room to remember who claimed it, and it changes nothing.
        assert!(!votes.is_new_claim(&late, &b));
        assert!(!votes.is_new_claim(&late, &id(3, 1, 1)));
        assert!(!votes.is_new_claim(&"peer0".into(), &b));
    }

    /// TestVoteSet_MakeCommit, and back.
    #[test]
    fn commit_leaves_out_votes_for_other_blocks() {
        let (keys, vals) = keys(10);
        let block = id(1, 1, 1);
        let mut votes = set(&vals, Precommit);
        for i in 0..6 {
            votes.add(vote(&keys, i, Precommit, &block)).unwrap();
        }
        assert_eq!(votes.make_extended_commit(), None);
        votes.add(vote(&keys, 6, Precommit, &id(2, 1, 1))).unwrap();
        votes.add(vote(&keys, 7, Precommit, &block)).unwrap();
        votes
            .add(vote(&keys, 8, Precommit, &BlockId::default()))
            .unwrap();
        let mut commit = votes.make_extended_commit().unwrap();
        assert_eq!(commit.block_id, block);
        let present: Vec<_> =
            (0..10).filter(|&i| commit.vote(i).is_some()).collect();
        assert_eq!(present, [0, 1, 2, 3, 4, 5, 7, 8]);

        let restored =
            VoteSet::from_commit(CHAIN, &commit, vals.clone(), false).unwrap();
        assert_eq!(restored.make_extended_commit().as_ref(), Some(&commit));
        assert!(
            VoteSet::from_commit(CHAIN, &commit, vals.clone(), true).is_err()
        );
        commit.signatures[0] = ExtendedCommitSig::default();
        assert!(VoteSet::from_commit(CHAIN, &commit, vals, false).is_err());
    }

    #[test]
    fn extended_precommits_for_a_block_need_a_signed_extension() {
        let (keys, vals) = keys(4);
        let mut votes = VoteSet::new(CHAIN, 1, 0, Precommit, vals, true);
        let b = id(1, 1, 1);
        assert_eq!(
            votes.add(vote(&keys, 1, Precommit, &b)),
            Err(VoteError::InvalidSignature)
        );
        let signed = keys[1].vote(Precommit, 1, 0, &b, true);
        assert_eq!(votes.add(Arc::new(signed)), Ok(true));
        assert_eq!(
            votes.add(vote(&keys, 2, Precommit, &BlockId::default())),
            Ok(true)
        );
    }

    /// TestPeerCatchupRounds.
    #[test]
    fn each_peer_gets_two_rounds_ahead() {
        let (keys, vals) = keys(10);
        let mut votes = HeightVoteSet::new(CHAIN, 1, vals, false);
        let mut add = |round, peer: &str| {
            let v = keys[0].vote(Precommit, 1, round, &id(1, 1, 1), false);
            votes.add(Arc::new(v), &Some(peer.into()))
        };
        assert_eq!(add(999, "peer1"), Ok(true));
        assert_eq!(add(1000, "peer1"), Ok(true));
        assert_eq!(add(1001, "peer1"), Err(VoteError::UnwantedRound));
        assert_eq!(add(1001, "peer2"), Ok(true));
        votes.set_round(1000);
        assert_eq!(votes.round(), 1000);
        assert!(votes.precommits(999).unwrap().votes()[0].is_some());
        assert!((0..=1001).all(|r| votes.prevotes(r).is_some()));
    }
}
