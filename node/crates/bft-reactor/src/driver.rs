//! The consensus thread. Its rules are in `nibiru-bft`, "State Machine".

use std::collections::{BTreeSet, VecDeque};
use std::path::PathBuf;
use std::result::Result;
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use nibiru_bft::{BoxError, EvidencePool, Signer};
use nibiru_bft_consensus::{
    Action, ChainState, Config, Event, Halt, Input, Machine, RoundState, Step,
    Timeout, VoteSet,
};
use nibiru_bft_state::{Error as StateError, Executor, Store};
use nibiru_bft_types::*;
use nibiru_bft_wal::{repair, Error as WalError, Record, Wal};
use tokio::runtime::Handle;
use tokio::sync::{mpsc, watch};
use tokio::time::{sleep_until, Instant};
use tracing::{error, info, warn};

use crate::record;

/// Messages from peers that wait for the consensus thread.
pub const PEER_QUEUE: usize = 1000;
/// Requests from this node. The senders are few and each waits for room.
pub const CONTROL_QUEUE: usize = 16;

/// Hears each event on the consensus thread, inside the runtime of
/// [`Driver::run`]. Must not block or panic. Log replay is silent.
///
/// One input can cause several events. All of them come with the state after the
/// last one, so the height, round and step of an event are in the event.
pub type Listener = Box<dyn FnMut(&RoundState, &Event) + Send>;

/// The parts of a node that consensus uses.
pub struct Parts {
    /// The consensus log. Created if it does not exist.
    pub log: PathBuf,
    pub store: Arc<Store>,
    pub executor: Arc<Executor>,
    /// `None` on a node that never votes.
    pub signer: Option<Box<dyn Signer>>,
    pub evidence: Arc<dyn EvidencePool>,
    pub listener: Listener,
}

/// Why the consensus thread ended. The node must stop: going on could sign or
/// commit something wrong.
#[derive(Debug, thiserror::Error)]
pub enum Stopped {
    #[error(transparent)]
    Halt(#[from] Halt),
    #[error("{0}: {1}")]
    Failed(&'static str, #[source] BoxError),
}

trait Context<T> {
    fn or_stop(self, what: &'static str) -> Result<T, Stopped>;
}

impl<T, E: Into<BoxError>> Context<T> for Result<T, E> {
    fn or_stop(self, what: &'static str) -> Result<T, Stopped> {
        self.map_err(|e| Stopped::Failed(what, e.into()))
    }
}

/// The part of the state that the machine reads. `last_header_app_hash` is the
/// app hash in the header of the last block, `None` before the first.
pub fn chain_state(
    state: &State,
    last_header_app_hash: Option<Hash>,
) -> ChainState {
    ChainState {
        chain_id: state.chain_id.clone(),
        initial_height: state.initial_height,
        last_block_height: state.last_block_height,
        validators: state.validators.clone(),
        last_validators: state.last_validators.clone(),
        app_hash: state.app_hash.clone(),
        last_header_app_hash,
        next_block_commit_wait: state
            .next_block_commit_wait_millis
            .map(Duration::from_millis),
        max_block_bytes: state.consensus_params.block.max_bytes,
        vote_extensions_enable_height: state
            .consensus_params
            .vote_extensions_enable_height,
    }
}

/// How the rest of the node reaches the consensus thread.
#[derive(Clone)]
pub struct Inbox {
    /// `Proposal`, `BlockPart`, `Vote` and `PeerMaj23` with a peer. Wait for
    /// room, so that the peer is slowed down.
    pub peers: mpsc::Sender<Input>,
    /// `TxsAvailable`.
    pub control: mpsc::Sender<Input>,
    /// The newest state.
    pub state: watch::Receiver<Arc<RoundState>>,
}

pub struct Driver {
    machine: Machine,
    /// After the last committed block.
    state: State,
    parts: Parts,
    log: Wal,
    /// Our own proposals, parts and votes. They go before anything else.
    own: VecDeque<Input>,
    timer: Option<(Instant, Timeout)>,
    last_timeout: Option<Timeout>,
    /// Height, round, type and validator of the conflicting votes that the
    /// evidence pool has heard of.
    reported: BTreeSet<(i64, i32, VoteType, i32)>,
    replaying: bool,
    peers: mpsc::Receiver<Input>,
    control: mpsc::Receiver<Input>,
    round_state: watch::Sender<Arc<RoundState>>,
}

impl Driver {
    /// Starts after the last block of `state`, which the application and the
    /// block store must have, and handles what the log holds for the height
    /// after it.
    pub fn new(
        config: Config,
        state: State,
        mut parts: Parts,
    ) -> Result<(Self, Inbox), Stopped> {
        let last = state.last_block_height;
        let (mut app_hash, mut last_commit) = (None, None);
        if last > 0 {
            let missing = || {
                BoxError::from(format!("the store lacks the commit of {last}"))
            };
            let read = "read the last block";
            // A node that started from a snapshot lacks this block.
            let meta = parts.store.meta(last).or_stop(read)?;
            app_hash = meta.map(|meta| meta.header.app_hash);
            let extensions =
                state.consensus_params.vote_extensions_enabled(last);
            let commit = if extensions {
                parts.store.extended_commit(last).or_stop(read)?
            } else {
                parts
                    .store
                    .seen_commit(last)
                    .or_stop(read)?
                    .map(ExtendedCommit::from)
            };
            let commit = commit.ok_or_else(missing).or_stop(read)?;
            let validators = Arc::new(state.last_validators.clone());
            let votes = VoteSet::from_commit(
                &state.chain_id,
                &commit,
                validators,
                extensions,
            );
            last_commit = Some(votes.or_stop("check the last commit")?);
        }
        let me = address(&mut parts.signer);
        let machine = Machine::new(
            config,
            chain_state(&state, app_hash),
            last_commit,
            me,
            now(),
        )?;
        let (peers_in, peers) = mpsc::channel(PEER_QUEUE);
        let (control_in, control) = mpsc::channel(CONTROL_QUEUE);
        let (round_state, state_out) =
            watch::channel(Arc::new(machine.round_state().clone()));
        let mut driver = Driver {
            machine,
            state,
            log: Wal::open(&parts.log).or_stop("open the log")?,
            parts,
            own: VecDeque::new(),
            timer: None,
            last_timeout: None,
            reported: BTreeSet::new(),
            replaying: true,
            peers,
            control,
            round_state,
        };
        for input in driver.logged()? {
            driver.step(input)?;
        }
        driver.replaying = false;
        let rs = driver.machine.round_state();
        info!(
            height = rs.height,
            round = rs.round,
            step = ?rs.step,
            locked_round = rs.locked_round,
            "consensus goes on from its log"
        );
        Ok((
            driver,
            Inbox {
                peers: peers_in,
                control: control_in,
                state: state_out,
            },
        ))
    }

    /// What the log holds for the height being decided.
    fn logged(&mut self) -> Result<Vec<Input>, Stopped> {
        let inputs = match self.read_log() {
            Err(WalError::Corrupted(reason)) => {
                error!("repairing the consensus log: {reason}");
                repair(&self.parts.log).or_stop("repair the log")?;
                self.log = Wal::open(&self.parts.log).or_stop("open the log")?;
                self.read_log()
            }
            read => read,
        };
        let inputs = inputs.or_stop("read the log")?;
        if let Some(inputs) = inputs {
            return Ok(inputs);
        }
        // Block sync went past the log, or the node stopped between saving the
        // block and this record. The next restart looks for it.
        let height = self.state.last_block_height;
        info!(height, "the consensus log starts after this block");
        self.log
            .write_sync(Record::EndHeight(height))
            .or_stop("start the height in the log")?;
        Ok(vec![])
    }

    fn read_log(&mut self) -> Result<Option<Vec<Input>>, WalError> {
        // 0 before the first block, whatever the initial height is.
        let Some(mut log) =
            self.log.after_end_height(self.state.last_block_height)?
        else {
            return Ok(None);
        };
        let mut inputs = vec![];
        while let Some(entry) = log.next_entry()? {
            inputs.extend(record::to_input(entry.record));
        }
        Ok(Some(inputs))
    }

    /// Runs consensus on this thread until every [`Inbox`] is dropped.
    /// `runtime` supplies the timer.
    pub fn run(mut self, runtime: &Handle) -> Result<(), Stopped> {
        let _entered = runtime.enter();
        self.handle(Input::Start)?;
        loop {
            while let Some(input) = self.own.pop_front() {
                self.handle(input)?;
            }
            let Some(input) = runtime.block_on(self.next()) else {
                return Ok(());
            };
            self.handle(input)?;
        }
    }

    async fn next(&mut self) -> Option<Input> {
        let deadline = self.timer.map(|(at, _)| at);
        tokio::select! {
            // Peers come last, so that a flood of messages delays nothing else.
            biased;
            () = async { sleep_until(deadline.unwrap_or_else(Instant::now)).await },
                if deadline.is_some() => self.timer.take().map(|(_, t)| Input::Timeout(t)),
            Some(input) = self.control.recv() => Some(input),
            input = self.peers.recv() => input,
        }
    }

    fn handle(&mut self, input: Input) -> Result<(), Stopped> {
        let own = match &input {
            Input::Proposal { peer, .. }
            | Input::BlockPart { peer, .. }
            | Input::Vote { peer, .. } => Some(peer.is_none()),
            // A peer could fill the log with claims that change nothing.
            Input::PeerMaj23 {
                height,
                round,
                vote_type,
                block_id,
                peer,
            } => {
                let rs = self.machine.round_state();
                let votes = match vote_type {
                    VoteType::Prevote => rs.votes.prevotes(*round),
                    VoteType::Precommit => rs.votes.precommits(*round),
                };
                let new = *height == rs.height
                    && votes.is_some_and(|v| v.is_new_claim(peer, block_id));
                new.then_some(false)
            }
            Input::Timeout(_) => Some(false),
            _ => None,
        };
        if let (Some(own), Some(record)) = (own, record::from_input(&input)) {
            if own {
                self.log
                    .write_sync(record)
                    .or_stop("write our message to the log")?;
            } else {
                match self.log.write(record) {
                    // Nothing was written, and a peer must not be able to stop
                    // this node with a large message.
                    Err(e @ WalError::TooLarge(_)) => {
                        // Replay would not have it, so the machine must not.
                        warn!("dropped a message that the log cannot take: {e}");
                        return Ok(());
                    }
                    // Part of the record may be in the file, and our own
                    // messages must not follow it.
                    written => {
                        written.or_stop("write a peer's message to the log")?
                    }
                }
            }
        }
        self.step(input)
    }

    fn waits_for_round_0(&self) -> bool {
        self.machine.round_state().step == Step::NewHeight
    }

    /// One input, and the answers to all that the machine asks because of it.
    fn step(&mut self, input: Input) -> Result<(), Stopped> {
        let mut inputs = VecDeque::from([input]);
        while let Some(input) = inputs.pop_front() {
            let by_timeout = matches!(&input,
                Input::Timeout(t) if t.step == Step::NewHeight);
            let before = self.waits_for_round_0();
            let committed = matches!(input, Input::Committed(_));
            let actions = self.machine.step(now(), input)?;
            let started = (before || committed) && !self.waits_for_round_0();
            // With `skip_timeout_commit`, round 0 can start at once. Replay
            // starts it at this place in the log.
            if started && !by_timeout && !self.replaying {
                let height = self.machine.round_state().height;
                self.log
                    .write(Record::Timeout {
                        duration: Default::default(),
                        height,
                        round: 0,
                        step: Step::NewHeight as u8,
                    })
                    .or_stop("write the start of round 0 to the log")?;
            }
            self.round_state
                .send_replace(Arc::new(self.machine.round_state().clone()));
            for action in actions {
                inputs.extend(self.act(action)?);
            }
        }
        Ok(())
    }

    /// Does one action. Our own messages go to `own`; other answers are
    /// returned.
    fn act(&mut self, action: Action) -> Result<Option<Input>, Stopped> {
        match action {
            Action::ScheduleTimeout(timeout) => {
                if self.last_timeout.is_none_or(|last| timeout.replaces(&last)) {
                    self.timer =
                        Some((Instant::now() + timeout.duration, timeout));
                    self.last_timeout = Some(timeout);
                }
            }
            Action::CreateProposal {
                height,
                round,
                pol_round,
                valid,
                last_commit,
            } => {
                self.propose(height, round, pol_round, valid, last_commit)?;
            }
            Action::CheckProposal {
                height,
                round,
                block,
            } => {
                let executor = &self.parts.executor;
                let accepted = match executor.validate(&self.state, &block, true)
                {
                    Ok(()) => executor
                        .process_proposal(&self.state, &block)
                        .or_stop("process the proposal")?,
                    Err(e @ (StateError::Invalid(_) | StateError::Types(_))) => {
                        warn!(
                            height,
                            round, "the proposed block is invalid: {e}"
                        );
                        false
                    }
                    Err(e) => return Err(e).or_stop("validate the proposal"),
                };
                return Ok(Some(Input::ProposalChecked {
                    height,
                    round,
                    accepted,
                }));
            }
            Action::SignVote {
                vote,
                block,
                extend,
            } => self.sign_vote(vote, block, extend)?,
            Action::VerifyExtension { vote, peer } => {
                let accepted = self
                    .parts
                    .executor
                    .verify_vote_extension(&vote)
                    .or_stop("verify a vote extension")?;
                return Ok(Some(Input::ExtensionVerified {
                    vote,
                    peer,
                    accepted,
                }));
            }
            Action::Commit {
                block,
                parts,
                round,
                seen_commit,
            } => {
                return self
                    .commit(block, &parts, round, &seen_commit)
                    .map(Some);
            }
            Action::ReportConflictingVotes(first, second) => {
                // Peers can send a vote again and again. One pair is enough to
                // prove the fault, and the pool has limited room.
                let slot = (
                    first.height,
                    first.round,
                    first.vote_type,
                    first.validator_index,
                );
                if self.reported.insert(slot) {
                    self.parts.evidence.report_conflicting_votes(
                        Arc::unwrap_or_clone(first),
                        Arc::unwrap_or_clone(second),
                    );
                }
            }
            Action::Event(event) => {
                if self.replaying {
                    return Ok(None);
                }
                if let Event::NewRoundStep {
                    height,
                    round,
                    step,
                } = event
                {
                    let step = format!("RoundStep{step:?}");
                    if let Err(e) = self.log.write(Record::RoundState {
                        height,
                        round,
                        step,
                    }) {
                        error!("cannot write to the consensus log: {e}");
                    }
                }
                (self.parts.listener)(self.machine.round_state(), &event);
            }
        }
        Ok(None)
    }

    fn propose(
        &mut self,
        height: i64,
        round: i32,
        pol_round: i32,
        valid: Option<(Arc<Block>, Arc<PartSet>)>,
        last_commit: Option<ExtendedCommit>,
    ) -> Result<(), Stopped> {
        let Some(signer) = &mut self.parts.signer else {
            return Ok(());
        };
        let (block, parts) = match valid {
            Some(valid) => valid,
            None => {
                let Some(proposer) =
                    self.machine.round_state().validators.proposer()
                else {
                    return Ok(());
                };
                let block = self
                    .parts
                    .executor
                    .create_proposal(
                        &self.state,
                        last_commit.as_ref(),
                        proposer.address.clone(),
                    )
                    .or_stop("create a block")?;
                let parts = block.part_set();
                (Arc::new(block), Arc::new(parts))
            }
        };
        self.log.sync().or_stop("sync the log before a proposal")?;
        let mut proposal = Proposal {
            height,
            round,
            pol_round,
            block_id: BlockId {
                hash: block.hash(),
                parts: parts.header().clone(),
            },
            timestamp: now(),
            signature: Bytes::new(),
        };
        if let Err(e) = signer.sign_proposal(&self.state.chain_id, &mut proposal)
        {
            // Expected in replay: the log holds the proposal we signed.
            if !self.replaying {
                error!(height, round, "cannot sign the proposal: {e}");
            }
            return Ok(());
        }
        self.own.push_back(Input::Proposal {
            proposal,
            peer: None,
        });
        for part in (0..parts.header().total).filter_map(|i| parts.part(i)) {
            let part = Part::clone(part);
            self.own.push_back(Input::BlockPart {
                height,
                round,
                part,
                peer: None,
            });
        }
        Ok(())
    }

    fn sign_vote(
        &mut self,
        mut vote: Vote,
        block: Option<Arc<Block>>,
        extend: bool,
    ) -> Result<(), Stopped> {
        let Some(signer) = &mut self.parts.signer else {
            return Ok(());
        };
        if let Some(block) = &block {
            let executor = &self.parts.executor;
            executor
                .validate(&self.state, block, true)
                .or_stop("validate a block with +2/3 prevotes")?;
            if extend {
                vote.extension = executor
                    .extend_vote(&self.state, &vote, block)
                    .or_stop("extend our vote")?;
            }
        }
        self.log.sync().or_stop("sync the log before a vote")?;
        let (height, round) = (vote.height, vote.round);
        match signer.sign_vote(&self.state.chain_id, &mut vote) {
            Ok(()) => {
                // Signers sign the extension of every precommit, even an empty
                // one, but no node takes it while extensions are off.
                if !extend {
                    vote.extension_signature.clear();
                }
                self.own.push_back(Input::Vote { vote, peer: None });
            }
            Err(e) if !self.replaying => {
                error!(height, round, "cannot sign the vote: {e}")
            }
            Err(_) => {}
        }
        Ok(())
    }

    /// The order matters: a crash may come after any of these calls.
    fn commit(
        &mut self,
        block: Arc<Block>,
        parts: &PartSet,
        round: i32,
        seen_commit: &ExtendedCommit,
    ) -> Result<Input, Stopped> {
        let height = block.header.height;
        let Parts {
            store, executor, ..
        } = &self.parts;
        executor
            .validate(&self.state, &block, true)
            .or_stop("validate the decided block")?;
        // The store has it if the node stopped after this step.
        if store.height().or_stop("read the block store")? < height {
            let extensions =
                self.state.consensus_params.vote_extensions_enabled(height);
            store
                .save_block(&block, parts, seen_commit, extensions)
                .or_stop("save the block")?;
        }
        self.log
            .write_sync(Record::EndHeight(height))
            .or_stop("write the end of the height to the log")?;
        self.state = executor
            .apply(&self.state, seen_commit.block_id.clone(), block.clone())
            .or_stop("apply the block")?;
        info!(height, round, txs = block.txs.len(), "committed a block");
        // Late precommits for this block can still conflict.
        self.reported.retain(|(reported, ..)| *reported >= height);
        // The signer may have another key now.
        self.machine.set_validator(address(&mut self.parts.signer));
        Ok(Input::Committed(chain_state(
            &self.state,
            Some(block.header.app_hash.clone()),
        )))
    }
}

fn address(signer: &mut Option<Box<dyn Signer>>) -> Option<Address> {
    match signer.as_mut()?.public_key() {
        Ok(key) => Some(Bytes::copy_from_slice(&key.address())),
        Err(e) => {
            error!(
                "cannot get the validator key, so this node does not vote: {e}"
            );
            None
        }
    }
}

pub(crate) fn now() -> Time {
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_nanos());
    Time::from_unix_nanos(i64::try_from(nanos).unwrap_or(i64::MAX))
}

#[cfg(test)]
#[path = "driver_test.rs"]
mod tests;
