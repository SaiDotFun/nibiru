//! Validators with keys, and `Net`: a driver, an application and the other
//! validators around one machine.

use std::collections::VecDeque;
use std::sync::Arc;
use std::time::Duration;

use ed25519_consensus::SigningKey;
use nibiru_bft_types::*;

use crate::*;

pub const CHAIN: &str = "test-chain";

pub struct Key {
    index: i32,
    address: Address,
    key: SigningKey,
}

impl Key {
    /// `n` validators of equal power, in the order of the set. The first one
    /// proposes in round 0 of the first height.
    pub fn set(n: u8) -> (Vec<Key>, ValidatorSet) {
        let keys: Vec<_> = (0..n).map(|i| SigningKey::from([i; 32])).collect();
        let public =
            |key: &SigningKey| PublicKey(key.verification_key().to_bytes());
        let validators = ValidatorSet::new(
            keys.iter().map(|k| Validator::new(public(k), 10)).collect(),
        )
        .unwrap();
        let mut keys: Vec<_> = keys
            .into_iter()
            .map(|key| {
                let address = Bytes::copy_from_slice(&public(&key).address());
                let (index, _) = validators.get_by_address(&address).unwrap();
                Key {
                    index: index as i32,
                    address,
                    key,
                }
            })
            .collect();
        keys.sort_by_key(|k| k.index);
        (keys, validators)
    }

    fn sign(&self, bytes: &[u8]) -> Bytes {
        Bytes::copy_from_slice(&self.key.sign(bytes).to_bytes())
    }

    fn sign_vote(&self, vote: &mut Vote, extend: bool) {
        vote.signature = self.sign(&vote.sign_bytes(CHAIN));
        if extend {
            vote.extension = Bytes::from_static(b"extension");
            vote.extension_signature =
                self.sign(&vote.extension_sign_bytes(CHAIN));
        }
    }

    pub fn vote(
        &self,
        kind: VoteType,
        height: i64,
        round: i32,
        id: &BlockId,
        ext: bool,
    ) -> Vote {
        let mut vote = Vote {
            vote_type: kind,
            height,
            round,
            block_id: id.clone(),
            timestamp: Time::new(1_700_000_000, 0).unwrap(),
            validator_address: self.address.clone(),
            validator_index: self.index,
            signature: Bytes::new(),
            extension: Bytes::new(),
            extension_signature: Bytes::new(),
        };
        self.sign_vote(&mut vote, ext);
        vote
    }
}

/// The machine under test is validator 0.
pub struct Net {
    pub m: Machine,
    keys: Vec<Key>,
    pub now: Time,
    /// The height at which the other validators sign.
    pub height: i64,
    /// The app hash after the next block.
    pub app_hash: Hash,
    pub accept: bool,
    pub accept_extensions: bool,
    /// Leave `CheckProposal` or `Commit` unanswered.
    pub hold_check: bool,
    pub hold_commit: bool,

    pub events: Vec<Event>,
    pub signed: Vec<Vote>,
    pub committed: Vec<BlockId>,
    pub last_commits: Vec<Option<ExtendedCommit>>,
    pub conflicts: usize,
    pub extended: usize,
    pub verified: usize,
    pub timer: Option<Timeout>,
    last_timer: Option<Timeout>,
    pending: Option<Arc<Block>>,
    /// The inputs that a driver logs.
    pub log: Vec<Input>,
    replaying: bool,
}

impl Net {
    pub fn new(validators: u8) -> Self {
        Self::with(validators, |_, _| {})
    }

    pub fn with(
        validators: u8,
        change: impl FnOnce(&mut Config, &mut ChainState),
    ) -> Self {
        let ms = Duration::from_millis;
        let (keys, validators) = Key::set(validators);
        // TestConsensusConfig in bft/config/config.go.
        let mut config = Config {
            timeout_propose: ms(40),
            timeout_propose_delta: ms(1),
            timeout_prevote: ms(10),
            timeout_prevote_delta: ms(1),
            timeout_precommit: ms(10),
            timeout_precommit_delta: ms(1),
            timeout_commit: ms(10),
            skip_timeout_commit: true,
            create_empty_blocks: true,
            create_empty_blocks_interval: Duration::ZERO,
        };
        let mut state = ChainState {
            chain_id: CHAIN.into(),
            initial_height: 1,
            last_block_height: 0,
            last_validators: validators.clone(),
            validators,
            app_hash: Hash::new(),
            last_header_app_hash: None,
            next_block_commit_wait: None,
            max_block_bytes: 1 << 22,
            vote_extensions_enable_height: 0,
        };
        change(&mut config, &mut state);
        let now = Time::new(1_700_000_000, 0).unwrap();
        let me = Some(keys[0].address.clone());
        let height = state.initial_height;
        Net {
            m: Machine::new(config, state, None, me, now).unwrap(),
            keys,
            now,
            height,
            app_hash: Hash::new(),
            accept: true,
            accept_extensions: true,
            hold_check: false,
            hold_commit: false,
            events: vec![],
            signed: vec![],
            committed: vec![],
            last_commits: vec![],
            conflicts: 0,
            extended: 0,
            verified: 0,
            timer: None,
            last_timer: None,
            pending: None,
            log: vec![],
            replaying: false,
        }
    }

    /// A new node of the same validator, after the replay of `log`.
    pub fn restarted(&self, log: Vec<Input>) -> Self {
        let mut net = Net::new(self.keys.len() as u8);
        net.replaying = true;
        for input in log {
            net.input(input);
        }
        net.replaying = false;
        net
    }

    pub fn rs(&self) -> &RoundState {
        self.m.round_state()
    }

    pub fn proposer(&self) -> usize {
        let proposer = &self.rs().validators.proposer().unwrap().address;
        self.keys
            .iter()
            .position(|k| k.address == *proposer)
            .unwrap()
    }

    /// Jumps into a round, like Go's `startTestRound`.
    pub fn start_round(&mut self, round: i32) {
        self.m.enter_round_for_test(self.now, self.height, round);
        self.run_out();
    }

    /// Does the actions the machine has queued, and all that follow.
    pub fn run_out(&mut self) {
        let actions = self.m.take_actions();
        self.run(actions, VecDeque::new());
    }

    pub fn input(&mut self, input: Input) {
        self.run(vec![], VecDeque::from([input]));
    }

    fn run(&mut self, actions: Vec<Action>, mut inputs: VecDeque<Input>) {
        self.act(actions, &mut inputs);
        while let Some(input) = inputs.pop_front() {
            if matches!(
                input,
                Input::Proposal { .. }
                    | Input::BlockPart { .. }
                    | Input::Vote { .. }
                    | Input::PeerMaj23 { .. }
                    | Input::Timeout(_)
            ) {
                self.log.push(input.clone());
            }
            let actions = self.m.step(self.now, input).unwrap();
            self.act(actions, &mut inputs);
        }
    }

    fn act(&mut self, actions: Vec<Action>, inputs: &mut VecDeque<Input>) {
        for action in actions {
            match action {
                // Our own messages come from the log.
                Action::CreateProposal { .. } | Action::SignVote { .. }
                    if self.replaying => {}
                Action::ScheduleTimeout(t) => {
                    if self.last_timer.is_none_or(|last| t.replaces(&last)) {
                        self.timer = Some(t);
                        self.last_timer = Some(t);
                    }
                }
                Action::CreateProposal {
                    round,
                    pol_round,
                    valid,
                    last_commit,
                    ..
                } => {
                    let block = match valid {
                        Some((block, parts)) => full(block, (*parts).clone()),
                        None => {
                            let commit =
                                last_commit.as_ref().map(|c| c.to_commit());
                            self.make_block(vec![], commit.unwrap_or_default())
                        }
                    };
                    self.last_commits.push(last_commit);
                    let proposal =
                        self.sign_proposal(0, round, pol_round, &block);
                    inputs.push_back(Input::Proposal {
                        proposal,
                        peer: None,
                    });
                    let height = self.rs().height;
                    for i in 0..block.id.parts.total {
                        let part = (**block.parts.part(i).unwrap()).clone();
                        inputs.push_back(Input::BlockPart {
                            height,
                            round,
                            part,
                            peer: None,
                        });
                    }
                }
                Action::CheckProposal { height, round, .. } => {
                    if !self.hold_check {
                        let accepted = self.accept;
                        inputs.push_back(Input::ProposalChecked {
                            height,
                            round,
                            accepted,
                        });
                    }
                }
                Action::SignVote {
                    mut vote,
                    block,
                    extend,
                } => {
                    let for_block = vote.vote_type == VoteType::Precommit
                        && !vote.block_id.is_zero();
                    assert_eq!(block.is_some(), for_block);
                    self.extended += usize::from(extend);
                    self.keys[0].sign_vote(&mut vote, extend);
                    self.signed.push(vote.clone());
                    inputs.push_back(Input::Vote { vote, peer: None });
                }
                Action::VerifyExtension { vote, peer } => {
                    self.verified += 1;
                    let accepted = self.accept_extensions;
                    inputs.push_back(Input::ExtensionVerified {
                        vote,
                        peer,
                        accepted,
                    });
                }
                Action::Commit {
                    block,
                    parts,
                    seen_commit,
                    round,
                } => {
                    assert_eq!(seen_commit.block_id.hash, block.hash());
                    assert_eq!(seen_commit.block_id.parts, *parts.header());
                    assert_eq!(seen_commit.round, round);
                    self.committed.push(seen_commit.block_id);
                    self.pending = Some(block);
                    if !self.hold_commit {
                        inputs.push_back(self.execute());
                    }
                }
                Action::ReportConflictingVotes(..) => self.conflicts += 1,
                Action::Event(event) => self.events.push(event),
            }
        }
    }

    fn execute(&mut self) -> Input {
        let block = self.pending.take().expect("a block to commit");
        let mut state = self.m.chain_state().clone();
        state.last_block_height = block.header.height;
        state.last_validators = state.validators.clone();
        state.validators.increment_proposer_priority(1);
        state.last_header_app_hash = Some(block.header.app_hash.clone());
        state.app_hash = self.app_hash.clone();
        self.height = state.last_block_height + 1;
        Input::Committed(state)
    }

    pub fn commit(&mut self) {
        let input = self.execute();
        self.input(input);
    }

    /// Lets the timer run out, which must be for `step`.
    pub fn fire(&mut self, step: Step) {
        let timeout = self.timer.take().expect("a timer");
        assert_eq!(timeout.step, step, "{timeout:?}");
        let nanos =
            self.now.unix_nanos() as i64 + timeout.duration.as_nanos() as i64;
        self.now = Time::from_unix_nanos(nanos);
        self.input(Input::Timeout(timeout));
    }

    fn make_block(&self, txs: Vec<Bytes>, last_commit: Commit) -> FullBlock {
        let mut block = Block::new(self.height, txs, last_commit, vec![]);
        let state = self.m.chain_state();
        block.header.chain_id = CHAIN.into();
        block.header.time = self.now;
        block.header.validators_hash = state.validators.hash();
        block.header.next_validators_hash = state.validators.hash();
        block.header.app_hash = state.app_hash.clone();
        block.header.proposer_address = self.keys[0].address.clone();
        let parts = block.part_set();
        full(Arc::new(block), parts)
    }

    /// A valid block that differs by `tag`.
    pub fn block(&self, tag: u8) -> FullBlock {
        self.make_block(vec![vec![tag].into()], Commit::default())
    }

    pub fn sized_block(&self, tag: u8, bytes: usize) -> FullBlock {
        self.make_block(vec![vec![tag; bytes].into()], Commit::default())
    }

    pub fn sign_proposal(
        &self,
        by: usize,
        round: i32,
        pol_round: i32,
        b: &FullBlock,
    ) -> Proposal {
        let mut proposal = Proposal {
            height: self.height,
            round,
            pol_round,
            block_id: b.id.clone(),
            timestamp: self.now,
            signature: Bytes::new(),
        };
        proposal.signature = self.keys[by].sign(&proposal.sign_bytes(CHAIN));
        proposal
    }

    /// Validator `by` proposes `b` and sends its parts.
    pub fn propose(
        &mut self,
        by: usize,
        round: i32,
        pol_round: i32,
        b: &FullBlock,
    ) {
        let proposal = self.sign_proposal(by, round, pol_round, b);
        self.input(Input::Proposal {
            proposal,
            peer: Some("peer".into()),
        });
        self.parts(round, b);
    }

    pub fn parts(&mut self, round: i32, b: &FullBlock) {
        for i in 0..b.id.parts.total {
            self.part(round, b, i);
        }
    }

    pub fn part(&mut self, round: i32, b: &FullBlock, index: u32) {
        let part = (**b.parts.part(index).unwrap()).clone();
        let peer = Some("peer".into());
        self.input(Input::BlockPart {
            height: self.height,
            round,
            part,
            peer,
        });
    }

    pub fn sign(
        &self,
        by: usize,
        kind: VoteType,
        round: i32,
        id: &BlockId,
    ) -> Vote {
        let enable = self.m.chain_state().vote_extensions_enable_height;
        let extend = enable != 0
            && enable <= self.height
            && kind == VoteType::Precommit
            && !id.is_zero();
        self.sign_ext(by, kind, round, id, extend)
    }

    pub fn sign_ext(
        &self,
        by: usize,
        kind: VoteType,
        round: i32,
        id: &BlockId,
        e: bool,
    ) -> Vote {
        self.keys[by].vote(kind, self.height, round, id, e)
    }

    pub fn vote(&mut self, vote: Vote) {
        self.input(Input::Vote {
            vote,
            peer: Some("peer".into()),
        });
    }

    pub fn votes(
        &mut self,
        kind: VoteType,
        round: i32,
        id: &BlockId,
        by: &[usize],
    ) {
        let votes: Vec<_> =
            by.iter().map(|&i| self.sign(i, kind, round, id)).collect();
        for vote in votes {
            self.vote(vote);
        }
    }

    pub fn saw(&self, event: &Event) -> bool {
        self.events.contains(event)
    }

    pub fn proposed(&self) -> FullBlock {
        (**self.rs().proposal_block.as_ref().expect("a proposed block")).clone()
    }

    /// What this node voted for, if it did.
    pub fn own(&self, kind: VoteType, round: i32) -> Option<BlockId> {
        let votes = match kind {
            VoteType::Prevote => self.rs().votes.prevotes(round)?,
            VoteType::Precommit => self.rs().votes.precommits(round)?,
        };
        votes.votes()[0].as_ref().map(|v| v.block_id.clone())
    }

    /// Go's `validatePrecommit`: our vote, and what we are locked on.
    pub fn assert_precommit(
        &self,
        round: i32,
        id: &BlockId,
        locked_round: i32,
        locked: Option<&FullBlock>,
    ) {
        assert_eq!(self.own(VoteType::Precommit, round).as_ref(), Some(id));
        assert_eq!(self.rs().locked_round, locked_round);
        assert_eq!(self.rs().locked_block.as_deref(), locked);
    }
}

fn full(block: Arc<Block>, parts: PartSet) -> FullBlock {
    let id = BlockId {
        hash: block.hash(),
        parts: parts.header().clone(),
    };
    FullBlock {
        id,
        block,
        parts: Arc::new(parts),
    }
}
