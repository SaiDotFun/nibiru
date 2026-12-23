//! What we know a peer has: `PeerState` in `bft/consensus/reactor.go`.

use std::sync::Arc;

use nibiru_bft_consensus::{Step, VoteSet};
use nibiru_bft_types::*;
use rand::seq::IteratorRandom;
use rand::Rng;

use crate::NewRoundStep;

/// A peer's place in consensus and the parts and votes it has. An array is
/// `None` until we know its size.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PeerState {
    /// 0 until the peer reports its first step.
    pub height: i64,
    /// -1 if unknown, like the other rounds here.
    pub round: i32,
    pub step: Option<Step>,

    pub proposal: bool,
    pub parts_header: PartSetHeader,
    pub parts: Option<BitArray>,
    pub pol_round: i32,
    pub pol: Option<BitArray>,

    pub prevotes: Option<BitArray>,
    pub precommits: Option<BitArray>,
    /// Precommits for the height before.
    pub last_commit_round: i32,
    pub last_commit: Option<BitArray>,
    /// The round that decided the peer's height, if we know it.
    pub catchup_commit_round: i32,
    pub catchup_commit: Option<BitArray>,
}

/// Votes that we can send to a peer.
#[derive(Clone, Copy)]
pub enum Votes<'a> {
    Set(&'a VoteSet),
    /// A stored commit, for a peer that is behind.
    Commit(&'a ExtendedCommit),
}

impl Votes<'_> {
    fn len(&self) -> usize {
        match self {
            Self::Set(set) => set.votes().len(),
            Self::Commit(commit) => commit.signatures.len(),
        }
    }

    fn at(&self) -> (i64, i32, VoteType) {
        match self {
            Self::Set(set) => (set.height(), set.round(), set.vote_type()),
            Self::Commit(commit) => {
                (commit.height, commit.round, VoteType::Precommit)
            }
        }
    }

    fn is_commit(&self) -> bool {
        match self {
            Self::Set(set) => {
                set.vote_type() == VoteType::Precommit && set.maj23().is_some()
            }
            Self::Commit(_) => true,
        }
    }

    fn get(&self, index: usize) -> Option<Arc<Vote>> {
        match self {
            Self::Set(set) => set.votes().get(index)?.clone(),
            Self::Commit(commit) => commit.vote(index).map(Arc::new),
        }
    }

    fn has(&self, index: usize) -> bool {
        match self {
            Self::Set(set) => set.votes()[index].is_some(),
            Self::Commit(commit) => {
                commit.signatures[index].sig.flag != BlockIdFlag::Absent
            }
        }
    }
}

impl Default for PeerState {
    fn default() -> Self {
        PeerState {
            height: 0,
            round: -1,
            step: None,
            proposal: false,
            parts_header: PartSetHeader::default(),
            parts: None,
            pol_round: -1,
            pol: None,
            prevotes: None,
            precommits: None,
            last_commit_round: -1,
            last_commit: None,
            catchup_commit_round: -1,
            catchup_commit: None,
        }
    }
}

impl PeerState {
    pub fn set_has_proposal(&mut self, proposal: &Proposal) {
        if (self.height, self.round) != (proposal.height, proposal.round)
            || self.proposal
        {
            return;
        }
        self.proposal = true;
        // NewValidBlock may have set the parts.
        if self.parts.is_some() {
            return;
        }
        self.init_parts(&proposal.block_id.parts);
        self.pol_round = proposal.pol_round;
        self.pol = None;
    }

    /// Does nothing if the parts are known. The header must be one that passed
    /// a size check, because it sizes the array.
    pub fn init_parts(&mut self, header: &PartSetHeader) {
        if self.parts.is_none() {
            self.parts = Some(BitArray::new(header.total as usize));
            self.parts_header = header.clone();
        }
    }

    pub fn set_has_part(&mut self, height: i64, round: i32, index: u32) {
        if (self.height, self.round) == (height, round) {
            if let Some(parts) = &mut self.parts {
                parts.set(index as usize, true);
            }
        }
    }

    pub fn set_has_vote(
        &mut self,
        height: i64,
        round: i32,
        vote_type: VoteType,
        index: i32,
    ) {
        let votes = self.votes_mut(height, round, vote_type);
        if let (Some(votes), Ok(index)) = (votes, usize::try_from(index)) {
            votes.set(index, true);
        }
    }

    /// Makes room for votes. `validators` is how many vote at `height`.
    pub fn ensure_votes(&mut self, height: i64, validators: usize) {
        let new = || BitArray::new(validators);
        if self.height == height {
            self.prevotes.get_or_insert_with(new);
            self.precommits.get_or_insert_with(new);
            self.catchup_commit.get_or_insert_with(new);
            self.pol.get_or_insert_with(new);
        } else if height.checked_add(1) == Some(self.height) {
            self.last_commit.get_or_insert_with(new);
        }
    }

    /// A random vote that the peer lacks and has a use for. Call
    /// [`Self::set_has_vote`] once it is sent.
    pub fn pick_vote(
        &mut self,
        votes: Votes<'_>,
        rng: &mut impl Rng,
    ) -> Option<Arc<Vote>> {
        let size = votes.len();
        if size == 0 {
            return None;
        }
        let (height, round, vote_type) = votes.at();
        if votes.is_commit() {
            self.ensure_catchup_commit(height, round, size);
        }
        self.ensure_votes(height, size);
        let has = self.votes_mut(height, round, vote_type)?;
        let index = (0..size)
            .filter(|&i| votes.has(i) && !has.get(i))
            .choose(rng)?;
        votes.get(index)
    }

    fn ensure_catchup_commit(
        &mut self,
        height: i64,
        round: i32,
        validators: usize,
    ) {
        if self.height != height || self.catchup_commit_round == round {
            return;
        }
        self.catchup_commit_round = round;
        // While both are for one round, votes_mut uses `precommits`.
        // new_round_step copies them back when the peer leaves the round.
        self.catchup_commit = if round == self.round {
            self.precommits.clone()
        } else {
            Some(BitArray::new(validators))
        };
    }

    fn votes_mut(
        &mut self,
        height: i64,
        round: i32,
        vote_type: VoteType,
    ) -> Option<&mut BitArray> {
        use VoteType::{Precommit, Prevote};
        if self.height == height {
            if self.round == round {
                return match vote_type {
                    Prevote => self.prevotes.as_mut(),
                    Precommit => self.precommits.as_mut(),
                };
            }
            if self.catchup_commit_round == round {
                return match vote_type {
                    Prevote => None,
                    Precommit => self.catchup_commit.as_mut(),
                };
            }
            if self.pol_round == round && vote_type == Prevote {
                return self.pol.as_mut();
            }
        } else if height.checked_add(1) == Some(self.height)
            && self.last_commit_round == round
            && vote_type == Precommit
        {
            return self.last_commit.as_mut();
        }
        None
    }

    pub fn new_round_step(&mut self, m: &NewRoundStep) {
        if (m.height, m.round, Some(m.step))
            <= (self.height, self.round, self.step)
        {
            return;
        }
        let (height, round) = (self.height, self.round);
        self.height = m.height;
        self.round = m.round;
        self.step = Some(m.step);
        if (height, round) == (m.height, m.round) {
            return;
        }
        self.proposal = false;
        self.parts_header = PartSetHeader::default();
        self.parts = None;
        self.pol_round = -1;
        self.pol = None;
        self.prevotes = None;
        let precommits = self.precommits.take();
        if height == m.height {
            if self.catchup_commit_round == round {
                self.catchup_commit = precommits;
            } else if self.catchup_commit_round == m.round {
                self.precommits = self.catchup_commit.clone();
            }
            return;
        }
        let follows = height.checked_add(1) == Some(m.height)
            && round == m.last_commit_round;
        self.last_commit = precommits.filter(|_| follows);
        self.last_commit_round = m.last_commit_round;
        self.catchup_commit_round = -1;
        self.catchup_commit = None;
    }

    pub fn new_valid_block(
        &mut self,
        height: i64,
        round: i32,
        header: PartSetHeader,
        parts: BitArray,
        is_commit: bool,
    ) {
        if self.height == height && (self.round == round || is_commit) {
            self.parts_header = header;
            self.parts = Some(parts);
        }
    }

    pub fn proposal_pol(
        &mut self,
        height: i64,
        pol_round: i32,
        votes: BitArray,
    ) {
        if (self.height, self.pol_round) == (height, pol_round) {
            self.pol = Some(votes);
        }
    }

    /// The peer lists the votes it has for one block. `ours` are the votes we
    /// have for that block, or `None` if we are at another height. Votes for
    /// other blocks stay as we knew them.
    pub fn vote_set_bits(
        &mut self,
        height: i64,
        round: i32,
        vote_type: VoteType,
        votes: &BitArray,
        ours: Option<&BitArray>,
    ) {
        let Some(known) = self.votes_mut(height, round, vote_type) else {
            return;
        };
        let has = match ours {
            None => votes.clone(),
            Some(ours) => known.sub(ours).or(votes),
        };
        // The size stays ours. A message without an array changes nothing.
        if has.size() > 0 {
            let kept = known.clone();
            *known = BitArray::from_fn(kept.size(), |i| {
                // Words past the end of a shorter list keep what we knew.
                if i / 64 < has.size().div_ceil(64) {
                    has.get(i)
                } else {
                    kept.get(i)
                }
            });
        }
    }
}

#[cfg(test)]
#[path = "peer_state_test.rs"]
mod tests;
