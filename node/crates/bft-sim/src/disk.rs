//! What a simulated node keeps across a crash.

use std::sync::Arc;

use nibiru_bft_consensus::Input;
use nibiru_bft_types::{
    BlockId, ExtendedCommit, PartSet, Proposal, Vote, VoteType,
};

use crate::chain::{App, Chain, Key, Response};
use crate::rng::Rng;

/// Each part is written on its own, so a crash can leave them at different
/// heights.
pub struct Disk {
    /// The block store: one entry per height, from height 1.
    pub blocks: Vec<StoredBlock>,
    /// The saved consensus state.
    pub chain: Chain,
    /// The last saved answer to `FinalizeBlock`.
    pub response: Option<Response>,
    pub app: App,
    pub signer: Signer,
    /// Inputs since the last end-of-height record, and that record's height.
    log: Vec<Input>,
    log_ended: i64,
    synced: usize,
}

pub struct StoredBlock {
    pub id: BlockId,
    pub parts: Arc<PartSet>,
    pub seen_commit: ExtendedCommit,
}

impl Disk {
    pub fn new(chain: Chain, app: App) -> Self {
        Self {
            blocks: Vec::new(),
            chain,
            response: None,
            app,
            signer: Signer::default(),
            log: Vec::new(),
            log_ended: 0,
            synced: 0,
        }
    }

    pub fn log(&mut self, input: &Input) {
        let own = match input {
            Input::Proposal { peer, .. }
            | Input::BlockPart { peer, .. }
            | Input::Vote { peer, .. } => peer.is_none(),
            Input::PeerMaj23 { .. } | Input::Timeout(_) => false,
            _ => return,
        };
        self.log.push(input.clone());
        if own {
            self.sync();
        }
    }

    pub fn sync(&mut self) {
        self.synced = self.log.len();
    }

    /// Ends a height in the log, synced. Does nothing if it has ended.
    pub fn end_height(&mut self, height: i64) {
        if self.log_ended < height {
            self.log.clear();
            self.synced = 0;
            self.log_ended = height;
        }
    }

    /// Any part of the log written since the last sync may be gone, and so may
    /// the application's last commits.
    pub fn crash(&mut self, rng: &mut Rng) {
        let kept = rng.range(self.synced as u64, self.log.len() as u64 + 1);
        self.log.truncate(kept as usize);
        self.sync();
        self.signer.signed_since_crash = false;
        if rng.chance(200) {
            self.app.lose_commits(rng);
        }
    }

    pub fn logged(&self) -> Vec<Input> {
        self.log.clone()
    }
}

/// Signs at most one message per height, round and step, like the Go signer's
/// state file.
#[derive(Default)]
pub struct Signer {
    last: Option<((i64, i32, u8), Signed)>,
    /// Whether `last` is from after the last crash. Until then, the node may
    /// ask again for what it signed before.
    pub signed_since_crash: bool,
}

#[derive(Clone)]
enum Signed {
    Proposal(Proposal),
    Vote(Vote),
}

impl Signer {
    /// Returns the message to publish, or `None` when signing it could
    /// contradict an earlier signature.
    pub fn vote(&mut self, key: &Key, mut vote: Vote) -> Option<Vote> {
        let step = match vote.vote_type {
            VoteType::Prevote => 2,
            VoteType::Precommit => 3,
        };
        let at = (vote.height, vote.round, step);
        match &self.last {
            Some((last, _)) if *last > at => return None,
            Some((last, Signed::Vote(old))) if *last == at => {
                return (old.block_id == vote.block_id).then(|| old.clone());
            }
            _ => {}
        }
        key.sign_vote(&mut vote);
        self.last = Some((at, Signed::Vote(vote.clone())));
        self.signed_since_crash = true;
        Some(vote)
    }

    pub fn proposal(
        &mut self,
        key: &Key,
        mut new: Proposal,
    ) -> Option<Proposal> {
        let at = (new.height, new.round, 1);
        match &self.last {
            Some((last, _)) if *last > at => return None,
            Some((last, Signed::Proposal(old))) if *last == at => {
                let same = old.block_id == new.block_id
                    && old.pol_round == new.pol_round;
                return same.then(|| old.clone());
            }
            _ => {}
        }
        key.sign_proposal(&mut new);
        self.last = Some((at, Signed::Proposal(new.clone())));
        self.signed_since_crash = true;
        Some(new)
    }
}
