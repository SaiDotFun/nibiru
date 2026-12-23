//! Replays traces of `bft/consensus` recorded by `testdata/record.py`: the
//! same inputs must lead to the same votes, timers, events and state.
//!
//! `TRACE_DIR=dir cargo test trace` replays the traces in another folder.

use std::collections::VecDeque;
use std::path::PathBuf;
use std::result::Result;
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft_types::proto::{types as pb, Message};
use nibiru_bft_types::*;

use crate::*;

fn unhex(s: &str) -> Bytes {
    if s == "-" {
        return Bytes::new();
    }
    let byte = |i| u8::from_str_radix(&s[i..i + 2], 16).unwrap();
    (0..s.len()).step_by(2).map(byte).collect::<Vec<_>>().into()
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

fn decode<P: Message + Default, T: TryFrom<P>>(s: &str) -> T
where
    T::Error: std::fmt::Debug,
{
    P::decode(unhex(s)).unwrap().try_into().unwrap()
}

fn name(block: &Option<Arc<FullBlock>>) -> String {
    match block {
        None => "-".into(),
        Some(b) => {
            format!(
                "{}:{}:{}",
                hex(&b.id.hash),
                b.id.parts.total,
                hex(&b.id.parts.hash)
            )
        }
    }
}

/// The `rs` line of a trace.
fn describe(rs: &RoundState) -> String {
    let parts = rs.proposal_block_parts.as_ref().map_or("-".into(), |p| {
        format!(
            "{}:{}:{}",
            p.header().total,
            hex(&p.header().hash),
            p.count()
        )
    });
    format!(
        "rs {} {} {} {} {} {} {} {} {} {parts} {} {}",
        rs.height,
        rs.round,
        rs.step as u8,
        rs.locked_round,
        name(&rs.locked_block),
        rs.valid_round,
        name(&rs.valid_block),
        rs.proposal.is_some(),
        name(&rs.proposal_block),
        rs.commit_round,
        rs.triggered_timeout_precommit,
    )
}

/// Timers whose length depends on the clock are compared without it.
fn timer(height: i64, round: i32, step: u8, nanos: i64) -> String {
    let nanos = if step <= Step::NewRound as u8 {
        0
    } else {
        nanos
    };
    format!("timer {height} {round} {step} {nanos}")
}

#[derive(Default)]
struct Outputs {
    /// Timers, conflicts and events, each in order.
    timers: Vec<String>,
    conflicts: Vec<String>,
    events: Vec<String>,
}

struct Replay {
    machine: Machine,
    chain: ChainState,
    /// What our node asked to be signed and has not seen come back.
    votes: VecDeque<Vote>,
    proposals: VecDeque<Action>,
    checked: usize,
    /// Every difference, and the input at which it showed.
    problems: Vec<String>,
}

impl Replay {
    fn compare<T: PartialEq + std::fmt::Debug>(
        &mut self,
        at: &str,
        what: &str,
        ours: T,
        go: T,
    ) {
        if ours != go {
            self.problems.push(format!(
                "{what} at {at}\n    ours {ours:?}\n    Go   {go:?}"
            ));
        }
    }

    /// Runs one input and answers what the machine asks, as Go does at once.
    fn step(
        &mut self,
        now: Time,
        input: Input,
        next: &mut Option<ChainState>,
        out: &mut Outputs,
    ) -> Result<(), Halt> {
        let mut inputs = VecDeque::from([input]);
        while let Some(input) = inputs.pop_front() {
            for action in self.machine.step(now, input)? {
                match action {
                    Action::ScheduleTimeout(t) => out.timers.push(timer(
                        t.height,
                        t.round,
                        t.step as u8,
                        t.duration.as_nanos() as i64,
                    )),
                    Action::CreateProposal { .. } => {
                        self.proposals.push_back(action)
                    }
                    Action::SignVote { vote, block, .. } => {
                        // The driver validates a block with +2/3 prevotes and
                        // stops if it is invalid.
                        if block.is_some_and(|block| {
                            block.header.app_hash != self.chain.app_hash
                        }) {
                            return Err(Halt(
                                "+2/3 for an invalid block".into(),
                            ));
                        }
                        self.votes.push_back(vote)
                    }
                    Action::CheckProposal {
                        height,
                        round,
                        block,
                    } => {
                        let accepted = block.header.app_hash
                            == self.chain.app_hash
                            && block.txs.iter().all(|tx| tx[..] != b"bad"[..]);
                        inputs.push_back(Input::ProposalChecked {
                            height,
                            round,
                            accepted,
                        });
                    }
                    Action::VerifyExtension { vote, peer } => {
                        let accepted = vote.extension[..] != b"bad"[..];
                        inputs.push_back(Input::ExtensionVerified {
                            vote,
                            peer,
                            accepted,
                        });
                    }
                    Action::Commit { block, .. } => {
                        out.events
                            .push(format!("commit {}", hex(&block.hash())));
                        let Some(chain) = next.take() else {
                            return Err(Halt(
                                "we commit, but Go does not".into(),
                            ));
                        };
                        self.chain = chain;
                        inputs.push_back(Input::Committed(self.chain.clone()));
                    }
                    Action::ReportConflictingVotes(a, b) => {
                        out.conflicts.push(format!(
                            "conflict {} {}",
                            hex(&a.signature),
                            hex(&b.signature)
                        ))
                    }
                    Action::Event(event) => {
                        out.events.extend(describe_event(event))
                    }
                }
            }
        }
        Ok(())
    }

    /// Our own message, as Go signed it, must be the next one we asked for. Go
    /// handles all of them before anything else.
    fn check_own(&mut self, at: &str, now: Time, input: &Input) {
        match input {
            Input::Vote { vote, peer: None } => {
                self.checked += 1;
                let unsigned = Vote {
                    timestamp: Time::ZERO,
                    signature: Bytes::new(),
                    extension: Bytes::new(),
                    extension_signature: Bytes::new(),
                    ..vote.clone()
                };
                let same = |ours: &Vote| {
                    Vote {
                        timestamp: Time::ZERO,
                        ..ours.clone()
                    } == unsigned
                };
                // After a difference, go on from the same vote.
                let Some(i) = self.votes.iter().position(same) else {
                    self.problems.push(format!(
                        "only Go votes at {at}\n    {unsigned:?}"
                    ));
                    return;
                };
                for ours in self.votes.drain(..i).collect::<Vec<_>>() {
                    self.problems
                        .push(format!("we vote first at {at}\n    {ours:?}"));
                }
                let ours =
                    self.votes.pop_front().unwrap().timestamp.unix_nanos();
                // Equal when the block's time decides. Otherwise it is the clock.
                let apart = (ours - vote.timestamp.unix_nanos()).abs();
                let from_block = ours > now.unix_nanos() + 60_000_000_000;
                if apart >= if from_block { 1 } else { 5_000_000_000 } {
                    self.problems
                        .push(format!("vote time at {at}: {apart} ns apart"));
                }
            }
            Input::Proposal {
                proposal: p,
                peer: None,
            } => {
                self.checked += 1;
                let Some(Action::CreateProposal {
                    height,
                    round,
                    pol_round,
                    valid,
                    ..
                }) = self.proposals.pop_front()
                else {
                    self.problems.push(format!("only Go proposes at {at}"));
                    return;
                };
                let ours = (height, round, pol_round);
                self.compare(
                    at,
                    "proposal",
                    ours,
                    (p.height, p.round, p.pol_round),
                );
                if let Some((block, parts)) = valid {
                    let ours = BlockId {
                        hash: block.hash(),
                        parts: parts.header().clone(),
                    };
                    self.compare(at, "proposed block", ours, p.block_id.clone());
                }
            }
            Input::BlockPart { peer: None, .. } => {}
            _ => {
                for ours in std::mem::take(&mut self.votes) {
                    self.problems
                        .push(format!("only we vote before {at}\n    {ours:?}"));
                }
                for ours in std::mem::take(&mut self.proposals) {
                    self.problems.push(format!(
                        "only we propose before {at}\n    {ours:?}"
                    ));
                }
            }
        }
    }
}

fn describe_event(event: Event) -> Option<String> {
    let at = |name, h: i64, r: i32| Some(format!("event {name} {h} {r}"));
    match event {
        Event::NewRoundStep {
            height,
            round,
            step,
        } => Some(format!("event NewRoundStep {height} {round} {step:?}")),
        Event::NewRound {
            height,
            round,
            proposer,
        } => Some(format!(
            "event NewRound {height} {round} {}",
            hex(&proposer)
        )),
        Event::CompleteProposal {
            height,
            round,
            block_id,
        } => Some(format!(
            "event CompleteProposal {height} {round} {}",
            hex(&block_id.hash)
        )),
        Event::VoteAdded { vote, .. } => {
            Some(format!("event Vote {}", hex(&vote.signature)))
        }
        Event::ValidBlock { height, round } => at("ValidBlock", height, round),
        Event::Polka { height, round } => at("Polka", height, round),
        Event::Lock { height, round } => at("Lock", height, round),
        Event::Relock { height, round } => at("Relock", height, round),
        Event::Unlock { height, round } => at("Unlock", height, round),
        Event::TimeoutPropose { height, round } => {
            at("TimeoutPropose", height, round)
        }
        Event::TimeoutWait { height, round } => at("TimeoutWait", height, round),
        Event::PartAdded { .. } | Event::Rejected { .. } => None,
    }
}

/// Only NewRoundStep keeps its step: the others happen within one.
fn trim_event(line: &str) -> String {
    let words: Vec<_> = line.split(' ').collect();
    match words[..] {
        ["event", "NewRoundStep" | "NewRound" | "CompleteProposal" | "Vote", ..] => {
            line.into()
        }
        ["event", ..] => words[..4].join(" "),
        _ => line.into(),
    }
}

fn parse_peer(s: &str) -> Option<PeerId> {
    (s != "-").then(|| s.to_owned())
}

fn parse_step(s: &str) -> Step {
    s.parse::<u32>().unwrap().try_into().unwrap()
}

fn parse_kind(s: &str) -> VoteType {
    s.parse::<i32>().unwrap().try_into().unwrap()
}

fn parse_input(words: &[&str]) -> Input {
    match *words {
        ["start"] => Input::Start,
        ["txs"] => Input::TxsAvailable,
        ["proposal", peer, p] => Input::Proposal {
            proposal: decode::<pb::Proposal, _>(p),
            peer: parse_peer(peer),
        },
        ["part", peer, height, round, p] => Input::BlockPart {
            height: height.parse().unwrap(),
            round: round.parse().unwrap(),
            part: decode::<pb::Part, _>(p),
            peer: parse_peer(peer),
        },
        ["vote", peer, v] => Input::Vote {
            vote: decode::<pb::Vote, _>(v),
            peer: parse_peer(peer),
        },
        ["maj23", peer, height, round, kind, id] => Input::PeerMaj23 {
            height: height.parse().unwrap(),
            round: round.parse().unwrap(),
            vote_type: parse_kind(kind),
            block_id: Some(pb::BlockId::decode(unhex(id)).unwrap())
                .try_into()
                .unwrap(),
            peer: peer.into(),
        },
        ["timeout", height, round, step] => Input::Timeout(Timeout {
            duration: Duration::ZERO,
            height: height.parse().unwrap(),
            round: round.parse().unwrap(),
            step: parse_step(step),
        }),
        _ => panic!("unknown input {words:?}"),
    }
}

fn parse_state(line: &str, config: &[&str]) -> ChainState {
    let w: Vec<_> = line.split(' ').collect();
    let validators: ValidatorSet = decode::<pb::ValidatorSet, _>(w[5]);
    let last_block_height = w[2].parse().unwrap();
    ChainState {
        chain_id: "test-chain".into(),
        initial_height: w[1].parse().unwrap(),
        last_block_height,
        last_validators: if w[6] == "-" {
            validators.clone()
        } else {
            decode::<pb::ValidatorSet, _>(w[6])
        },
        validators,
        app_hash: unhex(w[3]),
        last_header_app_hash: (last_block_height > 0).then(|| unhex(w[4])),
        next_block_commit_wait: None,
        max_block_bytes: config[6].parse().unwrap(),
        vote_extensions_enable_height: config[5].parse().unwrap(),
    }
}

/// `machine` is where the trace ended.
fn replay(trace: &str) -> Replay {
    let mut lines = trace.lines().peekable();
    let config: Vec<_> = lines.next().unwrap().split(' ').collect();
    let chain = parse_state(lines.next().unwrap(), &config);
    let ms = Duration::from_millis;
    let machine = Machine::new(
        Config {
            timeout_propose: ms(40),
            timeout_propose_delta: ms(1),
            timeout_prevote: ms(10),
            timeout_prevote_delta: ms(1),
            timeout_precommit: ms(10),
            timeout_precommit_delta: ms(1),
            timeout_commit: ms(10),
            skip_timeout_commit: config[2] == "true",
            create_empty_blocks: config[3] == "true",
            create_empty_blocks_interval: Duration::from_nanos(
                config[4].parse().unwrap(),
            ),
        },
        chain.clone(),
        None,
        Some(unhex(config[1])),
        Time::ZERO,
    )
    .unwrap();
    let mut r = Replay {
        machine,
        chain,
        votes: [].into(),
        proposals: [].into(),
        checked: 0,
        problems: vec![],
    };

    let mut number = 2;
    while let Some(line) = lines.next() {
        number += 1;
        let words: Vec<_> = line.split(' ').collect();
        assert_eq!(words[0], "in");
        let at = format!("line {number}: {}", &line[..line.len().min(120)]);
        let now = Time::from_unix_nanos(words[1].parse().unwrap());
        let (mut want, mut next, mut state, mut halted) =
            (Outputs::default(), None, None, false);
        while let Some(line) = lines.next_if(|l| !l.starts_with("in ")) {
            number += 1;
            let w: Vec<_> = line.split(' ').collect();
            match w[0] {
                "timer" => want.timers.push(timer(
                    w[1].parse().unwrap(),
                    w[2].parse().unwrap(),
                    w[3].parse().unwrap(),
                    w[4].parse().unwrap(),
                )),
                "conflict" => want.conflicts.push(line.to_lowercase()),
                "event" | "commit" => want.events.push(trim_event(line)),
                "state" => next = Some(parse_state(line, &config)),
                "rs" => state = Some(line),
                "halt" => halted = true,
                _ => panic!("unknown line {line}"),
            }
        }

        let input = parse_input(&words[2..]);
        r.check_own(&at, now, &input);
        let mut got = Outputs::default();
        let result = r.step(now, input, &mut next, &mut got);
        if halted {
            if result.is_ok() {
                r.problems.push(format!("only Go stops at {at}"));
            }
            break;
        }
        if let Err(e) = result {
            r.problems.push(format!("only we stop at {at}: {e}"));
            break;
        }
        r.compare(&at, "timers", got.timers, want.timers);
        r.compare(&at, "conflicts", got.conflicts, want.conflicts);
        if words[2] != "start" {
            r.compare(&at, "events", got.events, want.events);
        }
        let ours = describe(r.machine.round_state());
        r.compare(&at, "state", ours.as_str(), state.unwrap_or("none"));
        if next.is_some() {
            r.problems.push(format!("only Go commits at {at}"));
            break;
        }
    }
    r
}

#[test]
fn behaves_like_the_go_engine() {
    let dir = std::env::var_os("TRACE_DIR")
        .map(PathBuf::from)
        .unwrap_or_else(|| {
            PathBuf::from(concat!(
                env!("CARGO_MANIFEST_DIR"),
                "/testdata/traces"
            ))
        });
    let mut paths: Vec<_> = std::fs::read_dir(&dir)
        .unwrap()
        .map(|entry| entry.unwrap().path())
        .filter(|path| path.extension().is_some_and(|e| e == "trace"))
        .collect();
    paths.sort();
    assert!(!paths.is_empty(), "no traces in {}", dir.display());
    let (mut blocks, mut own, mut failed) = (0, 0, 0);
    for path in &paths {
        let replay = replay(&std::fs::read_to_string(path).unwrap());
        blocks += replay.machine.round_state().height - 1;
        own += replay.checked;
        if !replay.problems.is_empty() {
            failed += 1;
            println!(
                "{}: {} differences",
                path.display(),
                replay.problems.len()
            );
            for problem in &replay.problems {
                println!("  {problem}");
            }
        }
    }
    println!(
        "{} traces, {blocks} blocks, {own} own messages, {failed} differ",
        paths.len()
    );
    assert_eq!(failed, 0);
}
