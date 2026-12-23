//! The transitions of `bft/consensus/state.go`. Functions keep Go's names.

use std::result::Result;
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft_types::*;

use crate::vote_set::has_extension;
use crate::*;

/// Least time between a block and the votes for it.
const TIME_IOTA: Duration = Duration::from_millis(1);

/// A decoded block with the parts it came from.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct FullBlock {
    pub id: BlockId,
    pub block: Arc<Block>,
    pub parts: Arc<PartSet>,
}

/// What this node knows about the height it is deciding. Cheap to clone except
/// for `votes` and `last_commit`, which hold one pointer per vote.
#[derive(Clone, Debug)]
pub struct RoundState {
    pub height: i64,
    pub round: i32,
    pub step: Step,
    /// When round 0 begins.
    pub start_time: Time,
    /// When +2/3 precommits for a block were first seen. `None` at startup.
    pub commit_time: Option<Time>,
    /// Priorities are those of `round`.
    pub validators: Arc<ValidatorSet>,
    pub proposal: Option<Arc<Proposal>>,
    pub proposal_block: Option<Arc<FullBlock>>,
    /// The parts being collected, possibly for a block with no proposal.
    pub proposal_block_parts: Option<Arc<PartSet>>,
    pub locked_round: i32,
    pub locked_block: Option<Arc<FullBlock>>,
    /// The last round with +2/3 prevotes for a block we have, and that block.
    pub valid_round: i32,
    pub valid_block: Option<Arc<FullBlock>>,
    pub votes: HeightVoteSet,
    /// -1 until +2/3 precommits for a block.
    pub commit_round: i32,
    /// Precommits for the previous height.
    pub last_commit: Option<VoteSet>,
    pub triggered_timeout_precommit: bool,
}

pub struct Machine {
    config: Config,
    state: ChainState,
    rs: RoundState,
    me: Option<Address>,
    now: Time,
    out: Vec<Action>,
    /// The proposal under `Action::CheckProposal`.
    checking: Option<(i32, BlockId)>,
    /// +2/3 prevotes were in before that proposal was complete, so precommit
    /// right after our prevote.
    precommit_next: bool,
    /// `Action::Commit` is unanswered.
    committing: bool,
    /// All precommits were in at the commit, so skip the commit timeout.
    skip_commit_wait: bool,
    /// `Input::TxsAvailable` came while committing.
    txs_available: bool,
}

type Done = Result<(), Halt>;

fn halt<T>(reason: impl Into<String>) -> Result<T, Halt> {
    Err(Halt(reason.into()))
}

fn is(block: &Option<Arc<FullBlock>>, id: &BlockId) -> bool {
    block.as_ref().is_some_and(|b| b.id == *id)
}

impl ChainState {
    fn extensions_enabled(&self, height: i64) -> bool {
        self.vote_extensions_enable_height != 0
            && self.vote_extensions_enable_height <= height
    }

    fn max_bytes(&self) -> i64 {
        if self.max_block_bytes == -1 {
            MAX_BLOCK_SIZE
        } else {
            self.max_block_bytes
        }
    }
}

impl Machine {
    /// Starts at the height after `state`. `last_commit` holds the precommits
    /// for the last block, from the seen or extended commit; it is `None` only
    /// before the first block. `me` is this node's validator address, if it
    /// has a key.
    pub fn new(
        config: Config,
        state: ChainState,
        last_commit: Option<VoteSet>,
        me: Option<Address>,
        now: Time,
    ) -> Result<Self, Halt> {
        if state.last_block_height > 0
            && !last_commit.as_ref().is_some_and(|c| {
                c.height() == state.last_block_height
                    && c.maj23().is_some_and(|id| !id.is_zero())
            })
        {
            return halt(format!(
                "no commit for last block {}",
                state.last_block_height
            ));
        }
        let rs = Self::new_height(&config, &state, last_commit, None, now);
        Ok(Machine {
            config,
            state,
            rs,
            me,
            now,
            out: vec![],
            checking: None,
            precommit_next: false,
            committing: false,
            skip_commit_wait: false,
            txs_available: false,
        })
    }

    pub fn round_state(&self) -> &RoundState {
        &self.rs
    }

    pub fn chain_state(&self) -> &ChainState {
        &self.state
    }

    /// Changes the validator key. Go asks the signer again after each block.
    pub fn set_validator(&mut self, me: Option<Address>) {
        self.me = me;
    }

    /// Handles one input. After `Err` the state is undefined: stop the node.
    pub fn step(
        &mut self,
        now: Time,
        input: Input,
    ) -> Result<Vec<Action>, Halt> {
        self.now = now;
        self.handle(input)?;
        Ok(std::mem::take(&mut self.out))
    }

    #[cfg(test)]
    pub(crate) fn enter_round_for_test(
        &mut self,
        now: Time,
        height: i64,
        round: i32,
    ) {
        self.now = now;
        self.enter_new_round(height, round).unwrap();
    }

    #[cfg(test)]
    pub(crate) fn take_actions(&mut self) -> Vec<Action> {
        std::mem::take(&mut self.out)
    }

    fn handle(&mut self, input: Input) -> Done {
        match input {
            Input::Start => {
                self.new_step();
                self.schedule_round_0();
                Ok(())
            }
            Input::Committed(state) => self.committed(state),
            Input::Vote { vote, peer } => self.try_add_vote(vote, peer, false),
            Input::ExtensionVerified {
                vote,
                peer,
                accepted,
            } => {
                if !accepted {
                    self.reject(peer, Reject::Extension);
                    return Ok(());
                }
                self.try_add_vote(vote, peer, true)
            }
            Input::PeerMaj23 {
                height,
                round,
                vote_type,
                block_id,
                peer,
            } => {
                if height == self.rs.height {
                    if let Some(votes) = self.rs.votes.get_mut(round, vote_type)
                    {
                        if !votes.set_peer_maj23(peer.clone(), block_id) {
                            self.reject(Some(peer), Reject::PeerMaj23);
                        }
                    }
                }
                Ok(())
            }
            Input::TxsAvailable if self.committing => {
                self.txs_available = true;
                Ok(())
            }
            // The height is decided; nothing else can change it.
            _ if self.committing => Ok(()),
            Input::Proposal { proposal, peer } => {
                if let Err(reason) = self.set_proposal(proposal) {
                    self.reject(peer, reason);
                }
                Ok(())
            }
            Input::BlockPart {
                height,
                round,
                part,
                peer,
            } => self.add_proposal_block_part(height, round, part, peer),
            Input::Timeout(timeout) => self.handle_timeout(timeout),
            Input::TxsAvailable => self.handle_txs_available(),
            Input::ProposalChecked {
                height,
                round,
                accepted,
            } => {
                self.proposal_checked(height, round, accepted);
                Ok(())
            }
        }
    }

    // Output

    fn publish(&mut self, event: Event) {
        self.out.push(Action::Event(event));
    }

    fn reject(&mut self, peer: Option<PeerId>, reason: Reject) {
        self.publish(Event::Rejected { peer, reason });
    }

    fn new_step(&mut self) {
        let RoundState {
            height,
            round,
            step,
            ..
        } = self.rs;
        self.publish(Event::NewRoundStep {
            height,
            round,
            step,
        });
    }

    fn valid_block_event(&mut self) {
        let RoundState { height, round, .. } = self.rs;
        self.publish(Event::ValidBlock { height, round });
    }

    fn schedule_timeout(&mut self, duration: Duration, round: i32, step: Step) {
        let height = self.rs.height;
        self.out.push(Action::ScheduleTimeout(Timeout {
            duration,
            height,
            round,
            step,
        }));
    }

    fn schedule_round_0(&mut self) {
        self.schedule_timeout(
            since(self.rs.start_time, self.now),
            0,
            Step::NewHeight,
        );
    }

    // Heights

    fn new_height(
        config: &Config,
        state: &ChainState,
        last_commit: Option<VoteSet>,
        commit_time: Option<Time>,
        now: Time,
    ) -> RoundState {
        let height = match state.last_block_height {
            0 => state.initial_height,
            last => last + 1,
        };
        let validators = Arc::new(state.validators.clone());
        // The wait counts from the commit decision, so executing the block is
        // part of it.
        let wait = state
            .next_block_commit_wait
            .unwrap_or(config.timeout_commit);
        RoundState {
            height,
            round: 0,
            step: Step::NewHeight,
            start_time: plus(commit_time.unwrap_or(now), wait),
            commit_time,
            votes: HeightVoteSet::new(
                &state.chain_id,
                height,
                validators.clone(),
                state.extensions_enabled(height),
            ),
            validators,
            proposal: None,
            proposal_block: None,
            proposal_block_parts: None,
            locked_round: -1,
            locked_block: None,
            valid_round: -1,
            valid_block: None,
            commit_round: -1,
            last_commit,
            triggered_timeout_precommit: false,
        }
    }

    /// `updateToState` and the end of `finalizeCommit`.
    fn committed(&mut self, state: ChainState) -> Done {
        if !self.committing || state.last_block_height != self.rs.height {
            return halt(format!(
                "got the state after block {} while deciding {}",
                state.last_block_height, self.rs.height
            ));
        }
        let last_commit = self.rs.votes.take_precommits(self.rs.commit_round);
        self.rs = Self::new_height(
            &self.config,
            &state,
            last_commit,
            self.rs.commit_time,
            self.now,
        );
        self.state = state;
        self.committing = false;
        self.checking = None;
        self.new_step();
        self.schedule_round_0();
        if std::mem::take(&mut self.skip_commit_wait) {
            self.enter_new_round(self.rs.height, 0)?;
        }
        if std::mem::take(&mut self.txs_available) {
            self.handle_txs_available()?;
        }
        Ok(())
    }

    // Timers and the mempool

    fn handle_timeout(&mut self, t: Timeout) -> Done {
        let RoundState {
            height,
            round,
            step,
            ..
        } = self.rs;
        if t.height != height || (t.round, t.step) < (round, step) {
            return Ok(());
        }
        match t.step {
            Step::NewHeight => self.enter_new_round(t.height, 0),
            Step::NewRound => self.enter_propose(t.height, t.round),
            Step::Propose => {
                self.publish(Event::TimeoutPropose { height, round });
                self.enter_prevote(t.height, t.round);
                Ok(())
            }
            Step::PrevoteWait => {
                self.publish(Event::TimeoutWait { height, round });
                self.enter_precommit(t.height, t.round);
                Ok(())
            }
            Step::PrecommitWait => {
                self.publish(Event::TimeoutWait { height, round });
                self.enter_precommit(t.height, t.round);
                let Some(next) = t.round.checked_add(1) else {
                    return halt("out of rounds");
                };
                self.enter_new_round(t.height, next)
            }
            step => halt(format!("invalid timeout step {step:?}")),
        }
    }

    fn handle_txs_available(&mut self) -> Done {
        if self.rs.round != 0 {
            return Ok(());
        }
        match self.rs.step {
            // With a proof block due, enter_new_round proposes by itself.
            Step::NewHeight if !self.need_proof_block() => {
                // 1 ms more, so that this fires after the NewHeight timeout.
                let wait = since(self.rs.start_time, self.now)
                    + Duration::from_millis(1);
                self.schedule_timeout(wait, 0, Step::NewRound);
                Ok(())
            }
            Step::NewRound => self.enter_propose(self.rs.height, 0),
            _ => Ok(()),
        }
    }

    /// An empty block is due anyway, to sign the genesis or a new app hash.
    fn need_proof_block(&self) -> bool {
        self.rs.height == self.state.initial_height
            || self.state.last_header_app_hash.as_ref()
                != Some(&self.state.app_hash)
    }

    // Steps

    fn enter_new_round(&mut self, height: i64, round: i32) -> Done {
        let rs = &mut self.rs;
        if rs.height != height
            || round < rs.round
            || (rs.round == round && rs.step != Step::NewHeight)
        {
            return Ok(());
        }
        let Some(next) = round.checked_add(1) else {
            return halt("out of rounds");
        };
        if rs.round < round {
            Arc::make_mut(&mut rs.validators)
                .increment_proposer_priority((round - rs.round) as u32);
        }
        rs.round = round;
        rs.step = Step::NewRound;
        // In round 0 a proposal may have arrived during the commit wait.
        if round != 0 {
            rs.proposal = None;
            rs.proposal_block = None;
            rs.proposal_block_parts = None;
        }
        rs.votes.set_round(next);
        rs.triggered_timeout_precommit = false;
        let Some(proposer) = rs.validators.proposer() else {
            return halt("no validators");
        };
        let proposer = proposer.address.clone();
        self.publish(Event::NewRound {
            height,
            round,
            proposer,
        });

        let interval = self.config.create_empty_blocks_interval;
        let wait_for_txs =
            !self.config.create_empty_blocks || !interval.is_zero();
        if wait_for_txs && round == 0 && !self.need_proof_block() {
            if !interval.is_zero() {
                self.schedule_timeout(interval, round, Step::NewRound);
            }
            return Ok(());
        }
        self.enter_propose(height, round)
    }

    fn enter_propose(&mut self, height: i64, round: i32) -> Done {
        if self.is_past(height, round, Step::Propose) {
            return Ok(());
        }
        let c = &self.config;
        let wait = after(c.timeout_propose, c.timeout_propose_delta, round);
        self.schedule_timeout(wait, round, Step::Propose);

        let proposer = self.rs.validators.proposer().map(|v| &v.address);
        if self.me.is_some() && proposer == self.me.as_ref() {
            let last_commit = match &self.rs.last_commit {
                None => None,
                Some(votes) => match votes.make_extended_commit() {
                    None => return halt("last commit has no +2/3 majority"),
                    commit => commit,
                },
            };
            let valid = self.rs.valid_block.as_ref();
            self.out.push(Action::CreateProposal {
                height,
                round,
                pol_round: self.rs.valid_round,
                valid: valid.map(|b| (b.block.clone(), b.parts.clone())),
                last_commit,
            });
        }

        self.rs.round = round;
        self.rs.step = Step::Propose;
        self.new_step();
        if self.is_proposal_complete() {
            self.enter_prevote(height, round);
        }
        Ok(())
    }

    /// `(height, round, step)` is over, or not for this height.
    fn is_past(&self, height: i64, round: i32, step: Step) -> bool {
        self.rs.height != height
            || (round, step) <= (self.rs.round, self.rs.step)
    }

    /// We have the block and, if it was proposed before, the prevotes for it.
    fn is_proposal_complete(&self) -> bool {
        let Some(proposal) = &self.rs.proposal else {
            return false;
        };
        self.rs.proposal_block.is_some()
            && (proposal.pol_round < 0
                || self
                    .rs
                    .votes
                    .prevotes(proposal.pol_round)
                    .is_some_and(|v| v.maj23().is_some()))
    }

    fn enter_prevote(&mut self, height: i64, round: i32) {
        if self.is_past(height, round, Step::Prevote) {
            return;
        }
        // Votes carry the current round. Only a late timeout can differ, and
        // Go signs before it updates the round too.
        if let Some(locked) = &self.rs.locked_block {
            let id = locked.id.clone();
            self.sign_vote(VoteType::Prevote, id, None);
        } else if let Some(proposed) = &self.rs.proposal_block {
            let block = proposed.block.clone();
            self.checking = Some((round, proposed.id.clone()));
            self.precommit_next = false;
            self.out.push(Action::CheckProposal {
                height,
                round,
                block,
            });
        } else {
            self.sign_vote(VoteType::Prevote, BlockId::default(), None);
        }
        self.rs.round = round;
        self.rs.step = Step::Prevote;
        self.new_step();
    }

    /// The second half of `defaultDoPrevote`. A signer refuses a prevote after
    /// the precommit of the same round, so an answer that late is dropped.
    fn proposal_checked(&mut self, height: i64, round: i32, accepted: bool) {
        if (height, round) != (self.rs.height, self.rs.round)
            || self.rs.step >= Step::Precommit
        {
            return;
        }
        let Some((_, id)) = self.checking.take_if(|(r, _)| *r == round) else {
            return;
        };
        self.sign_vote(
            VoteType::Prevote,
            if accepted { id } else { BlockId::default() },
            None,
        );
        if std::mem::take(&mut self.precommit_next) {
            self.enter_precommit(height, round);
        }
    }

    fn enter_prevote_wait(&mut self, height: i64, round: i32) {
        if self.is_past(height, round, Step::PrevoteWait) {
            return;
        }
        let c = &self.config;
        let wait = after(c.timeout_prevote, c.timeout_prevote_delta, round);
        self.schedule_timeout(wait, round, Step::PrevoteWait);
        self.rs.round = round;
        self.rs.step = Step::PrevoteWait;
        self.new_step();
    }

    /// Lock and precommit the block that +2/3 prevoted in this round, if we
    /// have it. Otherwise precommit nil.
    fn enter_precommit(&mut self, height: i64, round: i32) {
        if self.is_past(height, round, Step::Precommit) {
            return;
        }
        let polka = self
            .rs
            .votes
            .prevotes(round)
            .and_then(|v| v.maj23())
            .cloned();
        let at = (self.rs.height, self.rs.round);
        if polka.is_some() {
            self.publish(Event::Polka {
                height: at.0,
                round: at.1,
            });
        }
        let precommit = match polka {
            None => None,
            Some(id) if id.is_zero() => {
                if self.rs.locked_block.is_some() {
                    self.unlock();
                }
                None
            }
            Some(id) if is(&self.rs.locked_block, &id) => {
                self.rs.locked_round = round;
                self.publish(Event::Relock {
                    height: at.0,
                    round: at.1,
                });
                self.rs.locked_block.clone()
            }
            Some(id) if is(&self.rs.proposal_block, &id) => {
                self.rs.locked_round = round;
                self.rs.locked_block = self.rs.proposal_block.clone();
                self.publish(Event::Lock {
                    height: at.0,
                    round: at.1,
                });
                self.rs.locked_block.clone()
            }
            Some(id) => {
                // +2/3 want a block we do not have: fetch it.
                self.collect_parts(&id);
                self.unlock();
                None
            }
        };
        let id = precommit.as_ref().map(|b| b.id.clone()).unwrap_or_default();
        self.sign_vote(
            VoteType::Precommit,
            id,
            precommit.map(|b| b.block.clone()),
        );
        self.rs.round = round;
        self.rs.step = Step::Precommit;
        self.new_step();
    }

    fn unlock(&mut self) {
        self.rs.locked_round = -1;
        self.rs.locked_block = None;
        let RoundState { height, round, .. } = self.rs;
        self.publish(Event::Unlock { height, round });
    }

    /// Drops the proposal block and starts collecting `id`, unless its parts
    /// are the ones being collected. Returns whether anything changed.
    fn collect_parts(&mut self, id: &BlockId) -> bool {
        if self
            .rs
            .proposal_block_parts
            .as_ref()
            .is_some_and(|p| *p.header() == id.parts)
        {
            return false;
        }
        self.rs.proposal_block = None;
        self.rs.proposal_block_parts =
            PartSet::from_header(id.parts.clone()).ok().map(Arc::new);
        true
    }

    fn enter_precommit_wait(&mut self, height: i64, round: i32) {
        let rs = &self.rs;
        if rs.height != height
            || round < rs.round
            || (rs.round == round && rs.triggered_timeout_precommit)
        {
            return;
        }
        let c = &self.config;
        let wait = after(c.timeout_precommit, c.timeout_precommit_delta, round);
        self.schedule_timeout(wait, round, Step::PrecommitWait);
        self.rs.triggered_timeout_precommit = true;
        self.new_step();
    }

    fn enter_commit(
        &mut self,
        height: i64,
        commit_round: i32,
        id: &BlockId,
    ) -> Done {
        if self.rs.height != height || self.rs.step >= Step::Commit {
            return Ok(());
        }
        // Go reports the new parts before the step, with the old step's round.
        if is(&self.rs.locked_block, id) {
            self.rs.proposal_block = self.rs.locked_block.clone();
            self.rs.proposal_block_parts =
                self.rs.locked_block.as_ref().map(|b| b.parts.clone());
        } else if !is(&self.rs.proposal_block, id) && self.collect_parts(id) {
            self.valid_block_event();
        }
        self.rs.step = Step::Commit;
        self.rs.commit_round = commit_round;
        self.rs.commit_time = Some(self.now);
        self.new_step();
        self.try_finalize_commit()
    }

    /// `tryFinalizeCommit` and the first half of `finalizeCommit`.
    fn try_finalize_commit(&mut self) -> Done {
        let round = self.rs.commit_round;
        let Some(votes) = self.rs.votes.precommits(round) else {
            return halt(format!("no precommits for commit round {round}"));
        };
        let Some(id) = votes.maj23().filter(|id| !id.is_zero()) else {
            return halt(format!(
                "commit round {round} has no +2/3 for a block"
            ));
        };
        let Some(full) = self.rs.proposal_block.as_ref().filter(|b| b.id == *id)
        else {
            return Ok(());
        };
        let Some(seen_commit) = votes.make_extended_commit() else {
            return halt("cannot make the commit");
        };
        self.out.push(Action::Commit {
            block: full.block.clone(),
            parts: full.parts.clone(),
            round,
            seen_commit,
        });
        self.committing = true;
        Ok(())
    }

    // Proposals

    fn set_proposal(&mut self, proposal: Proposal) -> Result<(), Reject> {
        let rs = &mut self.rs;
        if rs.proposal.is_some()
            || (proposal.height, proposal.round) != (rs.height, rs.round)
        {
            return Ok(());
        }
        if proposal.pol_round < -1 || proposal.pol_round >= proposal.round.max(0)
        {
            return Err(Reject::ProposalPolRound);
        }
        let proposer =
            rs.validators.proposer().ok_or(Reject::ProposalSignature)?;
        let bytes = proposal.sign_bytes(&self.state.chain_id);
        if !proposer.pub_key.verify(&bytes, &proposal.signature) {
            return Err(Reject::ProposalSignature);
        }
        if proposal
            .validate_block_size(self.state.max_block_bytes)
            .is_err()
        {
            return Err(Reject::TooManyParts);
        }
        // Parts are already set when +2/3 voted for a block we lack.
        if rs.proposal_block_parts.is_none() {
            let parts = PartSet::from_header(proposal.block_id.parts.clone())
                .map_err(|_| Reject::TooManyParts)?;
            rs.proposal_block_parts = Some(Arc::new(parts));
        }
        rs.proposal = Some(Arc::new(proposal));
        Ok(())
    }

    /// Any round will do: a block can be proposed again.
    fn add_proposal_block_part(
        &mut self,
        height: i64,
        round: i32,
        part: Part,
        peer: Option<PeerId>,
    ) -> Done {
        if height != self.rs.height {
            return Ok(());
        }
        let Some(parts) = &mut self.rs.proposal_block_parts else {
            return Ok(());
        };
        let index = part.index;
        match Arc::make_mut(parts).add(part) {
            Ok(true) => {}
            Ok(false) => return Ok(()),
            Err(e) => {
                // Parts of another round's block are expected here.
                if round == self.rs.round {
                    self.reject(peer, Reject::Part(e.to_string()));
                }
                return Ok(());
            }
        }
        let parts = parts.clone();
        self.publish(Event::PartAdded {
            height,
            round,
            index,
            peer: peer.clone(),
        });
        let max_bytes = self.state.max_bytes();
        if parts.byte_size() as i64 > max_bytes {
            self.reject(peer, Reject::BlockTooLarge(max_bytes));
            return Ok(());
        }
        if !parts.is_complete() {
            return Ok(());
        }
        let block = match Block::decode(parts.assemble().unwrap_or_default()) {
            Ok(block) => block,
            Err(e) => {
                self.reject(peer, Reject::Part(e.to_string()));
                return Ok(());
            }
        };
        let id = BlockId {
            hash: block.hash(),
            parts: parts.header().clone(),
        };
        self.rs.proposal_block = Some(Arc::new(FullBlock {
            id: id.clone(),
            block: Arc::new(block),
            parts,
        }));
        let round = self.rs.round;
        self.publish(Event::CompleteProposal {
            height,
            round,
            block_id: id,
        });
        self.handle_complete_proposal()
    }

    fn handle_complete_proposal(&mut self) -> Done {
        let RoundState {
            height,
            round,
            step,
            ..
        } = self.rs;
        let polka = self.rs.votes.prevotes(round).and_then(|v| v.maj23());
        let has_polka = polka.is_some();
        if polka
            .is_some_and(|id| !id.is_zero() && is(&self.rs.proposal_block, id))
            && self.rs.valid_round < round
        {
            self.rs.valid_round = round;
            self.rs.valid_block = self.rs.proposal_block.clone();
        }
        if step <= Step::Propose && self.is_proposal_complete() {
            self.enter_prevote(height, round);
            if has_polka {
                if self.checking.as_ref().is_some_and(|(r, _)| *r == round) {
                    self.precommit_next = true;
                } else {
                    self.enter_precommit(height, round);
                }
            }
        } else if step == Step::Commit {
            self.try_finalize_commit()?;
        }
        Ok(())
    }

    // Votes

    fn try_add_vote(
        &mut self,
        vote: Vote,
        peer: Option<PeerId>,
        extension_ok: bool,
    ) -> Done {
        match self.add_vote(vote, &peer, extension_ok) {
            Ok(done) => done,
            Err(error) => {
                if let VoteError::Conflicting { existing, new, .. } = &error {
                    // Two of our own mean that the signer's state was reset.
                    if self.me.as_ref() != Some(&new.validator_address) {
                        self.out.push(Action::ReportConflictingVotes(
                            existing.clone(),
                            new.clone(),
                        ));
                    }
                }
                self.reject(peer, Reject::Vote(error));
                Ok(())
            }
        }
    }

    fn add_vote(
        &mut self,
        vote: Vote,
        peer: &Option<PeerId>,
        extension_ok: bool,
    ) -> Result<Done, VoteError> {
        let height = self.rs.height;
        let kind = vote.vote_type;
        // A late precommit for the last block, during the commit wait.
        if kind == VoteType::Precommit
            && vote.height.checked_add(1) == Some(height)
        {
            if self.rs.step != Step::NewHeight {
                return Ok(Ok(()));
            }
            let Some(last_commit) = &mut self.rs.last_commit else {
                return Ok(Ok(()));
            };
            let vote = Arc::new(vote);
            let result = last_commit.add(vote.clone());
            let skip = self.config.skip_timeout_commit && last_commit.has_all();
            if !self.vote_added(&vote, peer, &result) {
                return result.map(|_| Ok(()));
            }
            let done = if skip {
                self.enter_new_round(height, 0)
            } else {
                Ok(())
            };
            return self.finish_vote(result, done);
        }
        if vote.height != height {
            return Ok(Ok(()));
        }

        if !self.state.extensions_enabled(height) {
            if has_extension(&vote) {
                return Err(VoteError::UnexpectedExtension);
            }
        } else if kind == VoteType::Precommit
            && !vote.block_id.is_zero()
            && !extension_ok
            && self.me.as_ref() != Some(&vote.validator_address)
        {
            self.check_signatures(&vote)?;
            self.out.push(Action::VerifyExtension {
                vote,
                peer: peer.clone(),
            });
            return Ok(Ok(()));
        }

        let vote = Arc::new(vote);
        let result = self.rs.votes.add(vote.clone(), peer);
        if !self.vote_added(&vote, peer, &result) {
            return result.map(|_| Ok(()));
        }
        let done = match kind {
            _ if self.committing => {
                let commit = self.rs.votes.precommits(self.rs.commit_round);
                self.skip_commit_wait = self.config.skip_timeout_commit
                    && commit.is_some_and(|c| c.has_all());
                Ok(())
            }
            VoteType::Prevote => self.prevote_added(vote.round),
            VoteType::Precommit => self.precommit_added(vote.round),
        };
        self.finish_vote(result, done)
    }

    /// Publishes a vote that counted, which a conflicting one may too.
    fn vote_added(
        &mut self,
        vote: &Arc<Vote>,
        peer: &Option<PeerId>,
        result: &Result<bool, VoteError>,
    ) -> bool {
        let added = matches!(
            result,
            Ok(true) | Err(VoteError::Conflicting { added: true, .. })
        );
        if added {
            self.publish(Event::VoteAdded {
                vote: vote.clone(),
                peer: peer.clone(),
            });
        }
        added
    }

    /// A broken invariant outranks a conflict.
    fn finish_vote(
        &self,
        result: Result<bool, VoteError>,
        done: Done,
    ) -> Result<Done, VoteError> {
        match done {
            Ok(()) => result.map(|_| Ok(())),
            halt => Ok(halt),
        }
    }

    /// So that a peer cannot make us ask the application about forged votes.
    fn check_signatures(&self, vote: &Vote) -> Result<(), VoteError> {
        let index = vote.validator_index;
        let validator = self
            .rs
            .validators
            .get(index)
            .ok_or(VoteError::InvalidIndex(index))?;
        if validator.address != vote.validator_address {
            return Err(VoteError::InvalidAddress(index));
        }
        let (chain_id, key) = (&self.state.chain_id, &validator.pub_key);
        if vote
            .verify(chain_id, key)
            .and_then(|()| vote.verify_extension(chain_id, key))
            .is_err()
        {
            return Err(VoteError::InvalidSignature);
        }
        Ok(())
    }

    fn prevote_added(&mut self, vote_round: i32) -> Done {
        let RoundState { height, round, .. } = self.rs;
        let Some(prevotes) = self.rs.votes.prevotes(vote_round) else {
            return Ok(());
        };
        let polka = prevotes.maj23().cloned();
        let any = prevotes.has_two_thirds_any();

        if let Some(id) = &polka {
            // Newer +2/3 prevotes for something else release our lock.
            if self.rs.locked_block.is_some()
                && !is(&self.rs.locked_block, id)
                && self.rs.locked_round < vote_round
                && vote_round <= round
            {
                self.unlock();
            }
            if !id.is_zero()
                && self.rs.valid_round < vote_round
                && vote_round == round
            {
                if is(&self.rs.proposal_block, id) {
                    self.rs.valid_round = vote_round;
                    self.rs.valid_block = self.rs.proposal_block.clone();
                } else {
                    self.rs.proposal_block = None;
                    self.collect_parts(id);
                }
                self.valid_block_event();
            }
        }

        if round < vote_round {
            if any {
                return self.enter_new_round(height, vote_round);
            }
        } else if round == vote_round && self.rs.step >= Step::Prevote {
            match polka {
                Some(id) if id.is_zero() || self.is_proposal_complete() => {
                    self.enter_precommit(height, vote_round);
                }
                _ if any => self.enter_prevote_wait(height, vote_round),
                _ => {}
            }
        } else if self
            .rs
            .proposal
            .as_ref()
            .is_some_and(|p| p.pol_round == vote_round)
            && self.is_proposal_complete()
        {
            self.enter_prevote(height, round);
        }
        Ok(())
    }

    fn precommit_added(&mut self, vote_round: i32) -> Done {
        let height = self.rs.height;
        let Some(precommits) = self.rs.votes.precommits(vote_round) else {
            return Ok(());
        };
        let any = precommits.has_two_thirds_any();
        let all = precommits.has_all();
        match precommits.maj23().cloned() {
            Some(id) => {
                self.enter_new_round(height, vote_round)?;
                self.enter_precommit(height, vote_round);
                if id.is_zero() {
                    self.enter_precommit_wait(height, vote_round);
                } else {
                    self.enter_commit(height, vote_round, &id)?;
                    self.skip_commit_wait = self.committing
                        && self.config.skip_timeout_commit
                        && all;
                }
            }
            None if self.rs.round <= vote_round && any => {
                self.enter_new_round(height, vote_round)?;
                self.enter_precommit_wait(height, vote_round);
            }
            None => {}
        }
        Ok(())
    }

    /// `signAddVote`: nothing unless we are a validator at this height.
    fn sign_vote(
        &mut self,
        kind: VoteType,
        block_id: BlockId,
        block: Option<Arc<Block>>,
    ) {
        let Some(me) = &self.me else { return };
        let Some((index, _)) = self.rs.validators.get_by_address(me) else {
            return;
        };
        let block_time = self
            .rs
            .locked_block
            .as_ref()
            .or(self.rs.proposal_block.as_ref());
        let timestamp = block_time.map_or(self.now, |b| {
            self.now.max(plus(b.block.header.time, TIME_IOTA))
        });
        let height = self.rs.height;
        let extend = kind == VoteType::Precommit
            && !block_id.is_zero()
            && self.state.extensions_enabled(height);
        let vote = Vote {
            vote_type: kind,
            height,
            round: self.rs.round,
            block_id,
            timestamp,
            validator_address: me.clone(),
            validator_index: index as i32,
            signature: Bytes::new(),
            extension: Bytes::new(),
            extension_signature: Bytes::new(),
        };
        self.out.push(Action::SignVote {
            vote,
            block,
            extend,
        });
    }
}

/// Times out of range for a block stay as they are.
fn plus(t: Time, d: Duration) -> Time {
    let nanos = i64::from(t.nanos()) + i64::from(d.subsec_nanos());
    let seconds = t.seconds() + d.as_secs() as i64 + nanos / 1_000_000_000;
    Time::new(seconds, (nanos % 1_000_000_000) as i32).unwrap_or(t)
}

fn since(later: Time, earlier: Time) -> Duration {
    let nanos = (later.unix_nanos() - earlier.unix_nanos()).max(0);
    Duration::from_nanos(u64::try_from(nanos).unwrap_or(u64::MAX))
}

fn after(base: Duration, delta: Duration, round: i32) -> Duration {
    base.saturating_add(delta.saturating_mul(round.max(0) as u32))
}

#[cfg(test)]
#[path = "machine_test.rs"]
mod tests;
