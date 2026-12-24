//! Runs one scenario and checks it.

use std::collections::{BTreeMap, BTreeSet, VecDeque};
use std::fmt::{self, Write};
use std::sync::Arc;

use nibiru_bft_consensus::{
    Action, Event as Published, Input, Machine, Timeout,
};
use nibiru_bft_types::{
    Block, BlockId, Bytes, ExtendedCommit, Part, PartSet, PartSetHeader,
    Proposal, Time, Vote, VoteType,
};

use crate::chain::{self, Key};
use crate::disk::{Disk, StoredBlock};
use crate::net::{LinkFaults, Links, Millis, Queue};
use crate::rng::Rng;
use crate::scenario::{Fault, Scenario};
use crate::schedule::{CrashAt, NetFault};

const GOSSIP_EVERY: Millis = 50;
/// Simulated time after healing in which every node must reach the goal.
const PROGRESS_LIMIT: Millis = 600_000;
/// Stops a run in which the clock no longer moves.
const MAX_EVENTS: u64 = 20_000_000;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Report {
    /// Hash of every step. Equal hashes mean equal runs.
    pub trace: u64,
    pub heights: i64,
    /// The latest round in which any block was decided.
    pub max_round: i32,
    pub crashes: u32,
    pub ended_at: Millis,
    pub seen: Seen,
}

/// How often each situation came up. A rule holds only as far as the runs
/// reached the cases that test it.
pub type Seen = BTreeMap<&'static str, u64>;

/// Every key of [`Seen`].
pub const SITUATIONS: [&str; 13] = [
    "app behind state",
    "conflicting votes",
    "crashed twice after a precommit",
    "decided after round 0",
    "extension refused",
    "last block applied again",
    "last block applied from saved response",
    "lock",
    "proposal refused",
    "relock",
    "same block proposed again",
    "signer refused",
    "unlock",
];

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Failure {
    pub seed: u64,
    pub slow_answers: bool,
    pub at: Millis,
    pub kind: Kind,
    pub reason: String,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Kind {
    /// Two blocks at one height.
    Fork,
    /// No progress after the network healed.
    Stall,
    /// Any other broken rule, or a state machine that stopped.
    Broken,
}

impl fmt::Display for Failure {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let answers = if self.slow_answers { "slow" } else { "at once" };
        write!(
            f,
            "seed {} at {} ms, answers {answers}: {}",
            self.seed, self.at, self.reason
        )
    }
}

/// Runs a scenario to the end. With `print`, writes every step to stderr.
pub fn run(scenario: &Scenario, print: bool) -> Result<Report, Failure> {
    let mut sim = Sim::new(scenario, print);
    sim.run().map_err(|(kind, reason)| Failure {
        seed: scenario.seed,
        slow_answers: scenario.slow_answers,
        at: sim.queue.now(),
        kind,
        reason,
    })
}

/// Why a node stopped in the middle of its work.
enum Stop {
    Crashed,
    Failed(Broken),
}

type Broken = (Kind, String);

fn broken<T>(reason: impl Into<String>) -> Result<T, Stop> {
    Err(Stop::Failed((Kind::Broken, reason.into())))
}

/// For errors that no correct node can see.
fn impossible(reason: impl ToString) -> Stop {
    Stop::Failed((Kind::Broken, reason.to_string()))
}

enum Event {
    Deliver {
        from: usize,
        to: usize,
        message: Message,
    },
    Timer {
        node: usize,
        life: u32,
        timeout: Timeout,
    },
    Answer {
        node: usize,
        life: u32,
        input: Input,
    },
    Executed {
        node: usize,
        life: u32,
    },
    Gossip {
        node: usize,
    },
    Network(NetFault),
    Heal,
}

#[derive(Clone)]
enum Message {
    Status(Box<Status>),
    Proposal(Proposal),
    Part {
        height: i64,
        round: i32,
        part: Part,
    },
    Vote(Vote),
    Maj23 {
        height: i64,
        round: i32,
        vote_type: VoteType,
        block_id: BlockId,
    },
}

type VoteKey = (i32, VoteType, i32, BlockId);

/// What a node tells its peers so that they can send what it lacks.
#[derive(Clone)]
struct Status {
    height: i64,
    round: i32,
    pol_round: i32,
    has_proposal: bool,
    /// The parts being collected and the indices still missing.
    parts: Option<(PartSetHeader, Vec<u32>)>,
    votes: BTreeSet<VoteKey>,
}

type Proposed = (Proposal, Arc<PartSet>);

struct Node {
    validator: Option<usize>,
    equivocates: bool,
    /// Signs with a key that only this node uses, and only by the rules.
    honest: bool,
    clock_ahead: Millis,
    disk: Disk,
    /// `None` while the node is down.
    machine: Option<Machine>,
    /// Counts restarts, so that timers and answers of an earlier life are
    /// dropped.
    life: u32,
    crash_at: Option<CrashAt>,
    executing: bool,
    /// The proposal under `CheckProposal` has no answer yet.
    unchecked: bool,
    /// The last precommit for a block that this node logged, and so may have
    /// sent. For the checks only, so a crash keeps it.
    precommitted: Option<(i64, i32, BlockId)>,
    /// Crashes since then, at the same height.
    crashes_since: u32,
    timer: Option<Timeout>,
    inbox: VecDeque<Input>,
    /// Votes the machine accepted at this height.
    votes: BTreeMap<VoteKey, Arc<Vote>>,
    /// An equivocator's competing proposals by round.
    forks: BTreeMap<i32, Vec<Proposed>>,
}

struct Sim<'a> {
    scenario: &'a Scenario,
    keys: Vec<Key>,
    nodes: Vec<Node>,
    queue: Queue<Event>,
    links: Links,
    rng: Rng,
    /// The block each height decided, from the first node to decide it.
    decided: Vec<BlockId>,
    /// Every vote by an honest validator: at most one block for each.
    honest_votes: BTreeMap<(usize, i64, i32, VoteType), BlockId>,
    trace: Trace,
    max_round: i32,
    crashes: u32,
    seen: Seen,
}

impl<'a> Sim<'a> {
    fn new(scenario: &'a Scenario, print: bool) -> Self {
        let mut rng = Rng::new(scenario.seed);
        let (keys, chain, app) = {
            let faulty: Vec<usize> =
                scenario.faulty.iter().map(|&(v, _)| v).collect();
            chain::genesis(&scenario.powers, &faulty, scenario.extensions_from)
        };

        let disk = || Disk::new(chain.clone(), app.clone());
        let mut nodes = Vec::new();
        for validator in 0..scenario.powers.len() {
            let fault = scenario
                .faulty
                .iter()
                .find(|&&(v, _)| v == validator)
                .map(|&(_, f)| f);
            let copies = match fault {
                Some(Fault::Silent) => 0,
                Some(Fault::Twins) => 2,
                Some(Fault::Equivocator) | None => 1,
            };
            for _ in 0..copies {
                nodes.push(Node::new(Some(validator), fault, disk(), &mut rng));
            }
        }
        for _ in 0..scenario.observers {
            nodes.push(Node::new(None, None, disk(), &mut rng));
        }

        let links = Links::new(nodes.len(), LinkFaults::HEALTHY, rng.fork());
        Self {
            scenario,
            keys,
            nodes,
            queue: Queue::default(),
            links,
            rng,
            decided: Vec::new(),
            honest_votes: BTreeMap::new(),
            trace: Trace {
                hash: 0xcbf2_9ce4_8422_2325,
                print,
            },
            max_round: 0,
            crashes: 0,
            seen: Seen::new(),
        }
    }

    fn run(&mut self) -> Result<Report, Broken> {
        let heal_at = self.scenario.heal_at;
        for &(at, fault) in &self.scenario.net_faults {
            self.queue.push(at, Event::Network(fault));
        }
        self.queue.push(heal_at, Event::Heal);
        for node in 0..self.nodes.len() {
            let offset = self.rng.range(0, GOSSIP_EVERY);
            self.queue.push(offset, Event::Gossip { node });
            self.start(node)?;
        }

        let mut goal = None;
        for _ in 0..MAX_EVENTS {
            if goal.is_none() && self.queue.now() > heal_at {
                goal = Some(
                    self.decided.len() as i64 + self.scenario.heights_after_heal,
                );
            }
            if let Some(goal) = goal {
                if self.live_nodes().all(|n| n.height() > goal) {
                    return Ok(Report {
                        trace: self.trace.hash,
                        heights: self.decided.len() as i64,
                        max_round: self.max_round,
                        crashes: self.crashes,
                        ended_at: self.queue.now(),
                        seen: self.seen.clone(),
                    });
                }
                if self.queue.now() > heal_at + PROGRESS_LIMIT {
                    let reason = format!(
                        "no progress to height {goal}: {}",
                        self.positions()
                    );
                    return Err((Kind::Stall, reason));
                }
            }
            // Gossip ticks never end, so there is always a next event.
            let Some(event) = self.queue.pop() else { break };
            self.handle(event)?;
        }
        Err((
            Kind::Stall,
            format!("stopped after {MAX_EVENTS} events: {}", self.positions()),
        ))
    }

    /// An equivocator's own machine may stop, so progress does not need it.
    fn live_nodes(&self) -> impl Iterator<Item = &Node> {
        self.nodes.iter().filter(|n| !n.equivocates)
    }

    fn positions(&self) -> String {
        let mut out = String::new();
        for (n, node) in self.nodes.iter().enumerate() {
            match &node.machine {
                Some(machine) => {
                    let rs = machine.round_state();
                    let _ = write!(
                        out,
                        "n{n} {}/{}/{:?} ",
                        rs.height, rs.round, rs.step
                    );
                }
                None => {
                    let _ = write!(out, "n{n} down at {} ", node.height());
                }
            }
        }
        out
    }

    fn handle(&mut self, event: Event) -> Result<(), Broken> {
        let now = self.queue.now();
        match event {
            Event::Network(fault) => {
                self.trace.line(format_args!("{now} {fault:?}"));
                match fault {
                    NetFault::Links(faults) => self.links.faults = faults,
                    NetFault::Partition => self.links.partition(),
                    NetFault::Join => self.links.join(),
                    NetFault::Crash(node, CrashAt::Once) => self.crash(node),
                    NetFault::Crash(node, at) => {
                        self.nodes[node].crash_at = Some(at)
                    }
                    NetFault::Restart(node) => self.restart(node)?,
                }
            }
            Event::Heal => {
                self.trace.line(format_args!("{now} heals"));
                self.links.faults = LinkFaults::HEALTHY;
                self.links.join();
                for node in 0..self.nodes.len() {
                    self.restart(node)?;
                }
            }
            Event::Gossip { node } => {
                self.queue.push(GOSSIP_EVERY, Event::Gossip { node });
                if let Some(status) = self.nodes[node].status() {
                    for peer in self.peers(node) {
                        self.send(
                            node,
                            peer,
                            Message::Status(Box::new(status.clone())),
                        );
                    }
                }
            }
            Event::Deliver { from, to, message } => {
                self.deliver(from, to, message)?
            }
            Event::Timer {
                node,
                life,
                timeout,
            } => {
                // Only the last timeout scheduled may fire.
                if self.nodes[node].life == life
                    && self.nodes[node].timer == Some(timeout)
                {
                    self.receive(node, Input::Timeout(timeout))?;
                }
            }
            Event::Answer { node, life, input } => {
                if self.nodes[node].life == life {
                    self.receive(node, input)?;
                }
            }
            Event::Executed { node, life } => {
                if self.nodes[node].life == life {
                    self.settle(node, |sim, n| {
                        sim.apply_last(n)?;
                        let node = &mut sim.nodes[n];
                        node.executing = false;
                        node.votes.clear();
                        node.forks.clear();
                        node.inbox.push_front(Input::Committed(
                            node.disk.chain.view(),
                        ));
                        sim.drain(n)
                    })?;
                }
            }
        }
        Ok(())
    }

    fn saw(&mut self, situation: &'static str) {
        *self.seen.entry(situation).or_insert(0) += 1;
    }

    fn peers(&self, node: usize) -> impl Iterator<Item = usize> {
        (0..self.nodes.len()).filter(move |&peer| peer != node)
    }

    fn send(&mut self, from: usize, to: usize, message: Message) {
        for delay in self.links.deliveries(from, to) {
            self.queue.push(
                delay,
                Event::Deliver {
                    from,
                    to,
                    message: message.clone(),
                },
            );
        }
    }

    // Node life cycle.

    fn restart(&mut self, n: usize) -> Result<(), Broken> {
        // A planned crash that did not strike yet is off.
        self.nodes[n].crash_at = None;
        if self.nodes[n].machine.is_some() {
            return Ok(());
        }
        self.start(n)
    }

    /// Starts a node from its disk, for the first time or after a crash.
    fn start(&mut self, n: usize) -> Result<(), Broken> {
        self.trace
            .line(format_args!("{} n{n} starts", self.queue.now()));
        self.settle(n, |sim, n| {
            sim.recover(n)?;
            let now = sim.time(n);
            let disk = &sim.nodes[n].disk;
            let last_commit = match disk.blocks.last() {
                Some(b) => Some(
                    disk.chain
                        .last_commit(&b.seen_commit)
                        .map_err(impossible)?,
                ),
                None => None,
            };
            let address = sim.nodes[n].validator.map(|v| sim.keys[v].address());
            let config = sim.scenario.config.clone();
            let machine = Machine::new(
                config,
                disk.chain.view(),
                last_commit,
                address,
                now,
            )
            .map_err(impossible)?;
            sim.nodes[n].machine = Some(machine);

            // As in Go, our own new messages wait until the log is replayed.
            for input in sim.nodes[n].disk.logged() {
                if sim.nodes[n].executing {
                    // The log completed the height. The rest of it is old.
                    break;
                }
                sim.step(n, input)?;
                while let Some(answer) = sim.nodes[n].take_answer() {
                    sim.step(n, answer)?;
                }
            }
            sim.nodes[n].inbox.push_back(Input::Start);
            sim.drain(n)
        })
    }

    /// Brings the application and the state up to the block store, by the table
    /// in bft/DESIGN.md, "Restart".
    fn recover(&mut self, n: usize) -> Result<(), Stop> {
        let disk = &mut self.nodes[n].disk;
        let stored = disk.blocks.len() as i64;
        let state = disk.chain.height() - 1;
        let app = disk.app.height();
        self.trace
            .line(format_args!("n{n} store {stored} state {state} app {app}"));
        if !(state..=state + 1).contains(&stored) || app > stored {
            return broken(format!(
                "cannot recover: store {stored} state {state} app {app}"
            ));
        }
        if app < state {
            *self.seen.entry("app behind state").or_insert(0) += 1;
        }
        for height in app + 1..=state {
            let id = &disk.blocks[height as usize - 1].id;
            let response = disk.app.finalize(height, id).map_err(impossible)?;
            disk.app.commit(&response);
        }
        if stored == state + 1 {
            self.saw(if app == stored {
                "last block applied from saved response"
            } else {
                "last block applied again"
            });
            self.apply_last(n)?;
        }
        let disk = &mut self.nodes[n].disk;
        if disk.app.hash() != disk.chain.view().app_hash {
            return broken(format!(
                "app hash differs from the state's at height {stored}"
            ));
        }
        // The crash may have come before the log ended the stored height.
        // Without this record a later restart cannot tell which inputs to
        // replay.
        disk.end_height(stored);
        Ok(())
    }

    /// The steps of a commit after the block is stored. A step that was done
    /// before a crash is not repeated.
    fn apply_last(&mut self, n: usize) -> Result<(), Stop> {
        let disk = &self.nodes[n].disk;
        let height = disk.chain.height();
        let Some(stored) = disk.blocks.get(height as usize - 1) else {
            return broken(format!("block {height} is not stored"));
        };
        let (id, block) = (
            stored.id.clone(),
            chain::decode(&stored.parts).map_err(impossible)?,
        );

        let response = if disk.app.height() < height {
            let response = disk.app.finalize(height, &id).map_err(impossible)?;
            self.commit_step(n)?;
            self.nodes[n].disk.response = Some(response.clone());
            self.commit_step(n)?;
            self.nodes[n].disk.app.commit(&response);
            self.commit_step(n)?;
            response
        } else {
            match &disk.response {
                Some(saved) if saved.height == height => saved.clone(),
                _ => {
                    return broken(format!(
                        "no saved response for height {height}"
                    ))
                }
            }
        };
        let disk = &mut self.nodes[n].disk;
        disk.chain = disk
            .chain
            .apply(&block, &id, &response)
            .map_err(impossible)?;
        self.commit_step(n)
    }

    fn crash(&mut self, n: usize) {
        let node = &mut self.nodes[n];
        if node.machine.take().is_none() {
            return;
        }
        node.disk.crash(&mut self.rng);
        node.life += 1;
        node.crash_at = None;
        node.executing = false;
        node.unchecked = false;
        node.timer = None;
        node.inbox.clear();
        node.votes.clear();
        node.forks.clear();
        let height = node.height();
        if node.precommitted.as_ref().is_some_and(|p| p.0 == height) {
            node.crashes_since += 1;
            if node.crashes_since == 2 {
                self.saw("crashed twice after a precommit");
            }
        }
        self.crashes += 1;
        self.trace
            .line(format_args!("{} n{n} crashes", self.queue.now()));
    }

    /// A point at which a planned crash may happen.
    fn crash_point(&mut self, n: usize) -> Result<(), Stop> {
        match &mut self.nodes[n].crash_at {
            Some(CrashAt::AnyStep(left)) if *left > 0 => *left -= 1,
            Some(CrashAt::AnyStep(_)) => {
                self.crash(n);
                return Err(Stop::Crashed);
            }
            _ => {}
        }
        Ok(())
    }

    /// The end of one step of committing a block.
    fn commit_step(&mut self, n: usize) -> Result<(), Stop> {
        match &mut self.nodes[n].crash_at {
            Some(CrashAt::CommitStep(left)) if *left > 0 => *left -= 1,
            Some(CrashAt::CommitStep(_)) => {
                self.crash(n);
                return Err(Stop::Crashed);
            }
            _ => {}
        }
        self.crash_point(n)
    }

    /// Runs work of one node. A crash ends only that node's work.
    fn settle(
        &mut self,
        n: usize,
        work: impl FnOnce(&mut Self, usize) -> Result<(), Stop>,
    ) -> Result<(), Broken> {
        match work(self, n) {
            Ok(()) | Err(Stop::Crashed) => Ok(()),
            // Its own contradictions may stop an equivocator's machine. A fork
            // counts whoever sees it, because the commit was checked.
            Err(Stop::Failed((Kind::Broken, _)))
                if self.nodes[n].equivocates =>
            {
                self.crash(n);
                Ok(())
            }
            Err(Stop::Failed((kind, reason))) => {
                Err((kind, format!("n{n}: {reason}")))
            }
        }
    }

    // Driving the state machine, by the rules in bft/DESIGN.md.

    fn time(&self, n: usize) -> Time {
        chain::time(self.queue.now() + self.nodes[n].clock_ahead)
    }

    fn receive(&mut self, n: usize, input: Input) -> Result<(), Broken> {
        if self.nodes[n].machine.is_none() {
            return Ok(());
        }
        self.nodes[n].inbox.push_back(input);
        self.settle(n, Self::drain)
    }

    fn drain(&mut self, n: usize) -> Result<(), Stop> {
        // Everything waits while a block executes.
        while !self.nodes[n].executing {
            let Some(input) = self.nodes[n].inbox.pop_front() else {
                break;
            };
            self.crash_point(n)?;
            let node = &mut self.nodes[n];
            node.disk.log(&input);
            if let Input::Vote { vote, peer: None } = &input {
                let last = node.precommitted.as_ref().map(|(h, r, _)| (*h, *r));
                // After a restart, an older one can be logged again.
                if vote.vote_type == VoteType::Precommit
                    && vote.block_id != BlockId::default()
                    && last < Some((vote.height, vote.round))
                {
                    let id = vote.block_id.clone();
                    node.precommitted = Some((vote.height, vote.round, id));
                    node.crashes_since = 0;
                }
            }
            self.crash_point(n)?;
            self.step(n, input)?;
        }
        Ok(())
    }

    fn step(&mut self, n: usize, input: Input) -> Result<(), Stop> {
        let now = self.time(n);
        if matches!(input, Input::ProposalChecked { .. }) {
            self.nodes[n].unchecked = false;
        }
        self.trace.line(format_args!(
            "{} n{n} {}",
            self.queue.now(),
            Brief(&input)
        ));
        let machine = self.nodes[n].machine.as_mut().ok_or(Stop::Crashed)?;
        let actions = machine.step(now, input).map_err(impossible)?;
        for action in actions {
            self.act(n, action)?;
        }
        Ok(())
    }

    fn act(&mut self, n: usize, action: Action) -> Result<(), Stop> {
        match action {
            Action::ScheduleTimeout(timeout) => {
                let node = &mut self.nodes[n];
                if node
                    .timer
                    .as_ref()
                    .map_or(true, |last| timeout.replaces(last))
                {
                    node.timer = Some(timeout);
                    let life = node.life;
                    let delay = timeout.duration.as_millis() as Millis;
                    self.queue.push(
                        delay,
                        Event::Timer {
                            node: n,
                            life,
                            timeout,
                        },
                    );
                }
            }
            Action::CreateProposal {
                height,
                round,
                pol_round,
                valid,
                last_commit,
            } => {
                self.propose(n, height, round, pol_round, valid, last_commit)?;
            }
            Action::CheckProposal {
                height,
                round,
                block,
            } => {
                self.nodes[n].unchecked = true;
                let accepted = self.nodes[n].disk.chain.accepts(&block);
                if !accepted {
                    self.saw("proposal refused");
                }
                self.answer(
                    n,
                    Input::ProposalChecked {
                        height,
                        round,
                        accepted,
                    },
                );
            }
            Action::VerifyExtension { vote, peer } => {
                let accepted = vote.extension == chain::extension(vote.height);
                if !accepted {
                    self.saw("extension refused");
                }
                self.answer(
                    n,
                    Input::ExtensionVerified {
                        vote,
                        peer,
                        accepted,
                    },
                );
            }
            Action::SignVote {
                vote,
                block,
                extend,
            } => self.vote(n, vote, block, extend)?,
            Action::Commit {
                block,
                parts,
                round,
                seen_commit,
            } => {
                self.commit(n, &block, parts, round, seen_commit)?;
            }
            Action::ReportConflictingVotes(a, b) => {
                self.saw("conflicting votes");
                self.check_conflict(&a, &b)?;
            }
            Action::Event(event) => match event {
                Published::VoteAdded { vote, .. } => {
                    let node = &mut self.nodes[n];
                    // The machine also takes late precommits for the last block.
                    if vote.height == node.height() {
                        node.votes.insert(key(&vote), vote);
                    }
                }
                Published::Lock { .. } => self.saw("lock"),
                Published::Relock { .. } => self.saw("relock"),
                Published::Unlock { .. } => self.saw("unlock"),
                _ => {}
            },
        }
        Ok(())
    }

    fn answer(&mut self, n: usize, input: Input) {
        if self.scenario.slow_answers {
            let delay = self.rng.range(0, 300);
            let life = self.nodes[n].life;
            self.queue.push(
                delay,
                Event::Answer {
                    node: n,
                    life,
                    input,
                },
            );
        } else {
            self.nodes[n].inbox.push_front(input);
        }
    }

    fn propose(
        &mut self,
        n: usize,
        height: i64,
        round: i32,
        pol_round: i32,
        valid: Option<(Arc<Block>, Arc<PartSet>)>,
        last_commit: Option<ExtendedCommit>,
    ) -> Result<(), Stop> {
        let Some(validator) = self.nodes[n].validator else {
            return broken("asked to propose without a key");
        };
        if valid.is_some() {
            self.saw("same block proposed again");
        }
        let now = self.time(n);
        let equivocates = self.nodes[n].equivocates;
        let mut proposals = Vec::new();
        for _ in 0..if equivocates { 2 } else { 1 } {
            let (id, parts) = match &valid {
                Some((block, parts)) if proposals.is_empty() => {
                    (chain::block_id(block, parts), parts.clone())
                }
                _ => {
                    let bad = equivocates && self.rng.chance(200);
                    let chain = &self.nodes[n].disk.chain;
                    let proposer = &self.keys[validator];
                    chain
                        .build(
                            last_commit.as_ref(),
                            proposer,
                            &mut self.rng,
                            bad,
                        )
                        .map_err(impossible)?
                }
            };
            let proposal = Proposal {
                height,
                round,
                pol_round,
                block_id: id,
                timestamp: now,
                signature: Bytes::new(),
            };
            proposals.push((proposal, parts));
        }

        self.nodes[n].disk.sync();
        self.crash_point(n)?;
        if equivocates {
            for (proposal, _) in &mut proposals {
                self.keys[validator].sign_proposal(proposal);
            }
            self.nodes[n].forks.insert(round, proposals.clone());
        }
        let (mut proposal, parts) = proposals.swap_remove(0);
        if !equivocates {
            let signer = &mut self.nodes[n].disk.signer;
            match signer.proposal(&self.keys[validator], proposal) {
                Some(signed) => proposal = signed,
                None => return self.refused(n),
            }
        }
        self.crash_point(n)?;
        let inbox = &mut self.nodes[n].inbox;
        inbox.push_back(Input::Proposal {
            proposal,
            peer: None,
        });
        for part in (0..parts.header().total).filter_map(|i| parts.part(i)) {
            let part = Part::clone(part);
            inbox.push_back(Input::BlockPart {
                height,
                round,
                part,
                peer: None,
            });
        }
        Ok(())
    }

    fn vote(
        &mut self,
        n: usize,
        mut vote: Vote,
        block: Option<Arc<Block>>,
        extend: bool,
    ) -> Result<(), Stop> {
        let Some(validator) = self.nodes[n].validator else {
            return broken("asked to vote without a key");
        };
        if block.is_some_and(|b| !self.nodes[n].disk.chain.accepts(&b)) {
            return broken("+2/3 prevoted an invalid block");
        }
        if extend {
            vote.extension = chain::extension(vote.height);
        }
        self.nodes[n].disk.sync();
        self.crash_point(n)?;
        let key = &self.keys[validator];
        if self.nodes[n].equivocates {
            key.sign_vote(&mut vote);
        } else {
            match self.nodes[n].disk.signer.vote(key, vote) {
                Some(signed) => vote = signed,
                None => return self.refused(n),
            }
        }
        if self.nodes[n].honest {
            self.check_vote(n, &vote)?;
            let slot = (validator, vote.height, vote.round, vote.vote_type);
            let first = self
                .honest_votes
                .entry(slot)
                .or_insert_with(|| vote.block_id.clone());
            if *first != vote.block_id {
                return broken(format!("signed two votes at {slot:?}"));
            }
        }
        self.crash_point(n)?;
        self.nodes[n]
            .inbox
            .push_back(Input::Vote { vote, peer: None });
        Ok(())
    }

    /// The voting rules that keep the chain from forking. To break one rarely
    /// leads to a fork, so the votes themselves are checked.
    fn check_vote(&self, n: usize, vote: &Vote) -> Result<(), Stop> {
        let (height, round) = (vote.height, vote.round);
        let node = &self.nodes[n];
        // With slow answers the machine may leave out the prevote. The driver
        // always answers first.
        if node.unchecked && !self.scenario.slow_answers {
            return broken(format!(
                "voted at {height}/{round} before it checked the proposal"
            ));
        }
        let polka = |round: i32| {
            node.disk.chain.majority(node.votes.values().filter(|v| {
                v.round == round && v.vote_type == VoteType::Prevote
            }))
        };
        let id = &vote.block_id;
        if vote.vote_type == VoteType::Prevote {
            if let Some((h, locked, block)) = &node.precommitted {
                let released = || {
                    (locked + 1..=round)
                        .any(|r| polka(r).is_some_and(|p| p != *block))
                };
                if *h == height && *locked < round && id != block && !released()
                {
                    return broken(format!(
                        "prevoted another block at {height}/{round}, \
                         locked since round {locked}"
                    ));
                }
            }
        } else if *id != BlockId::default() {
            if polka(round).as_ref() != Some(id) {
                return broken(format!(
                    "precommitted a block at {height}/{round} \
                     without +2/3 prevotes"
                ));
            }
        }
        Ok(())
    }

    /// Replay may ask again for older messages. Otherwise the state machine
    /// asked for two messages in one step, or went back.
    fn refused(&mut self, n: usize) -> Result<(), Stop> {
        self.saw("signer refused");
        if self.nodes[n].disk.signer.signed_since_crash {
            return broken("asked to sign out of order");
        }
        Ok(())
    }

    /// No one can prove a conflict by an honest validator.
    fn check_conflict(&self, a: &Vote, b: &Vote) -> Result<(), Stop> {
        let honest = self
            .nodes
            .iter()
            .filter(|n| n.honest)
            .filter_map(|n| n.validator)
            .any(|v| self.keys[v].address() == a.validator_address);
        let same_signer = a.validator_address == b.validator_address;
        if honest || a.block_id == b.block_id || !same_signer {
            return broken(format!("false conflict reported: {a:?} and {b:?}"));
        }
        Ok(())
    }

    fn commit(
        &mut self,
        n: usize,
        block: &Block,
        parts: Arc<PartSet>,
        round: i32,
        seen_commit: ExtendedCommit,
    ) -> Result<(), Stop> {
        let chain = &self.nodes[n].disk.chain;
        let id = chain::block_id(block, &parts);
        let height = chain.height();
        if !chain.accepts(block) {
            return broken(format!(
                "decided an invalid block at height {height}"
            ));
        }
        if !chain.decides(&seen_commit, &id) {
            return broken(format!("commit for height {height} lacks +2/3"));
        }
        match self.decided.get(height as usize - 1) {
            None => self.decided.push(id.clone()),
            Some(first) if *first == id => {}
            Some(first) => {
                let reason =
                    format!("fork at height {height}: {first:?} and {id:?}");
                return Err(Stop::Failed((Kind::Fork, reason)));
            }
        }
        self.max_round = self.max_round.max(round);
        if round > 0 {
            self.saw("decided after round 0");
        }
        self.trace
            .line(format_args!("n{n} decides {height}/{round} {:?}", id.hash));

        self.commit_step(n)?;
        self.nodes[n].disk.blocks.push(StoredBlock {
            id,
            parts,
            seen_commit,
        });
        self.commit_step(n)?;
        let node = &mut self.nodes[n];
        node.disk.end_height(height);
        node.executing = true;
        self.commit_step(n)?;
        let delay = self.rng.range(1, 200);
        let life = self.nodes[n].life;
        self.queue.push(delay, Event::Executed { node: n, life });
        Ok(())
    }

    // Gossip.

    fn deliver(
        &mut self,
        from: usize,
        to: usize,
        message: Message,
    ) -> Result<(), Broken> {
        let peer = format!("n{from}");
        let input = match message {
            Message::Status(status) => {
                self.reply(to, from, &status);
                return Ok(());
            }
            Message::Proposal(proposal) => Input::Proposal {
                proposal,
                peer: Some(peer),
            },
            Message::Part {
                height,
                round,
                part,
            } => Input::BlockPart {
                height,
                round,
                part,
                peer: Some(peer),
            },
            Message::Vote(vote) => Input::Vote {
                vote,
                peer: Some(peer),
            },
            Message::Maj23 {
                height,
                round,
                vote_type,
                block_id,
            } => Input::PeerMaj23 {
                height,
                round,
                vote_type,
                block_id,
                peer,
            },
        };
        self.receive(to, input)
    }

    /// Sends a peer what it lacks, chosen like `gossipDataRoutine` and
    /// `gossipVotesRoutine`: only votes for the peer's own round and its POL.
    fn reply(&mut self, n: usize, peer: usize, status: &Status) {
        let node = &self.nodes[n];
        let Some(machine) = &node.machine else { return };
        let mut out = Vec::new();
        if let Some(stored) = node.disk.blocks.get(status.height as usize - 1) {
            let commit = &stored.seen_commit;
            let votes: Vec<_> = chain::votes(commit).map(Arc::new).collect();
            out.push(Message::Maj23 {
                height: status.height,
                round: commit.round,
                vote_type: VoteType::Precommit,
                block_id: stored.id.clone(),
            });
            out.extend(missing_votes(votes.iter(), status));
            out.extend(missing_parts(&stored.parts, status));
        } else if node.height() == status.height && !node.executing {
            let rs = machine.round_state();
            let fork = node
                .forks
                .get(&status.round)
                .map(|forks| &forks[peer % forks.len()]);
            if let Some((proposal, parts)) = fork {
                if !status.has_proposal {
                    out.push(Message::Proposal(proposal.clone()));
                }
                out.extend(missing_parts(parts, status));
            } else {
                match &rs.proposal {
                    Some(p)
                        if rs.round == status.round && !status.has_proposal =>
                    {
                        out.push(Message::Proposal(Proposal::clone(p)));
                    }
                    _ => {}
                }
                if let Some(parts) = &rs.proposal_block_parts {
                    out.extend(missing_parts(parts, status));
                }
            }
            for round in [status.round, status.pol_round] {
                for vote_type in [VoteType::Prevote, VoteType::Precommit] {
                    let votes = || {
                        node.votes.values().filter(move |v| {
                            v.round == round && v.vote_type == vote_type
                        })
                    };
                    if let Some(block_id) = node.disk.chain.majority(votes()) {
                        out.push(Message::Maj23 {
                            height: status.height,
                            round,
                            vote_type,
                            block_id,
                        });
                    }
                    out.extend(missing_votes(votes(), status));
                }
            }
        }
        if self.nodes[n].equivocates {
            self.lie(n, status, &mut out);
        }
        for message in out {
            self.send(n, peer, message);
        }
    }

    /// Adds contradicting votes and false claims, and holds back true messages.
    fn lie(&mut self, n: usize, status: &Status, out: &mut Vec<Message>) {
        if self.rng.chance(300) {
            out.clear();
        }
        let Some(validator) = self.nodes[n].validator else {
            return;
        };
        let mut ids: Vec<BlockId> = self.nodes[n]
            .votes
            .values()
            .map(|v| v.block_id.clone())
            .collect();
        for (proposal, _) in self.nodes[n].forks.values().flatten() {
            ids.push(proposal.block_id.clone());
        }
        ids.push(BlockId::default());
        ids.sort();
        ids.dedup();
        let chain = &self.nodes[n].disk.chain;
        if status.height != chain.height() {
            return;
        }
        for vote_type in [VoteType::Prevote, VoteType::Precommit] {
            if !self.rng.chance(300) {
                continue;
            }
            let round = if self.rng.chance(100) {
                self.rng.range(0, status.round.max(0) as u64 + 4) as i32
            } else {
                status.round.max(0)
            };
            let block_id = ids[self.rng.index(ids.len())].clone();
            let now = chain::time(self.queue.now() + self.rng.range(0, 60_000));
            let signer = &self.keys[validator];
            let Some(mut vote) =
                chain.unsigned_vote(signer, vote_type, round, block_id, now)
            else {
                continue;
            };
            let extends = vote_type == VoteType::Precommit
                && vote.block_id != BlockId::default();
            if extends && chain.extensions_on() {
                // One in five extensions is one the application refuses.
                let of = status.height + i64::from(self.rng.chance(200));
                vote.extension = chain::extension(of);
            }
            signer.sign_vote(&mut vote);
            out.push(Message::Vote(vote));
        }
        if self.rng.chance(50) {
            out.push(Message::Maj23 {
                height: status.height,
                round: status.round.max(0),
                vote_type: VoteType::Prevote,
                block_id: ids[self.rng.index(ids.len())].clone(),
            });
        }
    }
}

impl Node {
    fn new(
        validator: Option<usize>,
        fault: Option<Fault>,
        disk: Disk,
        rng: &mut Rng,
    ) -> Self {
        Self {
            validator,
            equivocates: fault == Some(Fault::Equivocator),
            honest: validator.is_some() && fault.is_none(),
            clock_ahead: rng.range(0, 2_000),
            disk,
            machine: None,
            life: 0,
            crash_at: None,
            executing: false,
            unchecked: false,
            precommitted: None,
            crashes_since: 0,
            timer: None,
            inbox: VecDeque::new(),
            votes: BTreeMap::new(),
            forks: BTreeMap::new(),
        }
    }

    /// The height being decided.
    fn height(&self) -> i64 {
        self.disk.chain.height()
    }

    /// During replay, answers come before the next logged input and our own
    /// new messages stay queued.
    fn take_answer(&mut self) -> Option<Input> {
        match self.inbox.front()? {
            Input::ProposalChecked { .. } | Input::ExtensionVerified { .. } => {
                self.inbox.pop_front()
            }
            _ => None,
        }
    }

    fn status(&self) -> Option<Status> {
        if self.executing {
            return None;
        }
        let rs = self.machine.as_ref()?.round_state();
        Some(Status {
            height: rs.height,
            round: rs.round,
            pol_round: rs.proposal.as_ref().map_or(-1, |p| p.pol_round),
            has_proposal: rs.proposal.is_some(),
            parts: rs.proposal_block_parts.as_ref().map(|parts| {
                let missing = (0..parts.header().total)
                    .filter(|&i| parts.part(i).is_none())
                    .collect();
                (parts.header().clone(), missing)
            }),
            votes: self.votes.keys().cloned().collect(),
        })
    }
}

fn key(vote: &Vote) -> VoteKey {
    (
        vote.round,
        vote.vote_type,
        vote.validator_index,
        vote.block_id.clone(),
    )
}

fn missing_votes<'v>(
    votes: impl Iterator<Item = &'v Arc<Vote>> + 'v,
    status: &'v Status,
) -> impl Iterator<Item = Message> + 'v {
    votes
        .filter(|v| !status.votes.contains(&key(v)))
        .map(|v| Message::Vote(Vote::clone(v)))
}

/// Parts are useful only for the block the peer is collecting.
fn missing_parts(parts: &PartSet, status: &Status) -> Vec<Message> {
    let Some((header, missing)) = &status.parts else {
        return Vec::new();
    };
    if header != parts.header() {
        return Vec::new();
    }
    let (height, round) = (status.height, status.round);
    missing
        .iter()
        .filter_map(|&i| parts.part(i))
        .map(|part| Message::Part {
            height,
            round,
            part: Part::clone(part),
        })
        .collect()
}

/// FNV-1a over the trace lines, so that a run can be compared without
/// keeping its text.
struct Trace {
    hash: u64,
    print: bool,
}

impl Trace {
    fn line(&mut self, line: fmt::Arguments<'_>) {
        if self.print {
            eprintln!("{line}");
        }
        let _ = self.write_fmt(line);
        let _ = self.write_char('\n');
    }
}

impl Write for Trace {
    fn write_str(&mut self, s: &str) -> fmt::Result {
        for byte in s.bytes() {
            self.hash = (self.hash ^ u64::from(byte))
                .wrapping_mul(0x0000_0100_0000_01b3);
        }
        Ok(())
    }
}

/// An input on one line.
struct Brief<'i>(&'i Input);

impl fmt::Display for Brief<'_> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let from = |peer: &Option<String>| {
            peer.clone().unwrap_or_else(|| "self".into())
        };
        match self.0 {
            Input::Proposal { proposal: p, peer } => {
                write!(
                    f,
                    "proposal {}/{} pol {}",
                    p.height, p.round, p.pol_round
                )?;
                write!(f, " {} from {}", Short(&p.block_id), from(peer))
            }
            Input::BlockPart {
                height,
                round,
                part,
                peer,
            } => {
                write!(
                    f,
                    "part {height}/{round} #{} from {}",
                    part.index,
                    from(peer)
                )
            }
            Input::Vote { vote: v, peer } => {
                write!(
                    f,
                    "{:?} {}/{} v{}",
                    v.vote_type, v.height, v.round, v.validator_index
                )?;
                write!(f, " {} from {}", Short(&v.block_id), from(peer))
            }
            Input::PeerMaj23 {
                height,
                round,
                vote_type,
                block_id,
                peer,
            } => {
                write!(
                    f,
                    "maj23 {vote_type:?} {height}/{round} {} from {peer}",
                    Short(block_id)
                )
            }
            Input::Committed(state) => {
                write!(f, "committed {}", state.last_block_height)
            }
            Input::Timeout(t) => {
                write!(f, "timeout {}/{}/{:?}", t.height, t.round, t.step)
            }
            Input::ProposalChecked {
                height,
                round,
                accepted,
            } => {
                write!(f, "checked {height}/{round} {accepted}")
            }
            Input::ExtensionVerified {
                vote: v, accepted, ..
            } => {
                write!(
                    f,
                    "extension {}/{} v{} {accepted}",
                    v.height, v.round, v.validator_index
                )
            }
            Input::Start => write!(f, "start"),
            Input::TxsAvailable => write!(f, "txs available"),
        }
    }
}

struct Short<'b>(&'b BlockId);

impl fmt::Display for Short<'_> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if self.0.hash.is_empty() {
            return write!(f, "nil");
        }
        self.0
            .hash
            .iter()
            .take(4)
            .try_for_each(|b| write!(f, "{b:02x}"))
    }
}
