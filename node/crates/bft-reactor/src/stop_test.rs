//! Stops a validator at each point between its lock and its precommit, and
//! starts it again from its files.

use std::sync::Mutex;

use super::*;

#[derive(Clone, Copy, Debug, PartialEq)]
enum Stop {
    /// Locked, and nothing is signed.
    BeforeSigning,
    /// The signer has saved its state, and the vote is not in the log.
    BeforeLogging,
    /// The vote is in the log, and nobody has seen it.
    BeforeSending,
}

/// Every vote that the key has signed, over all starts.
type Signed = Arc<Mutex<Vec<Vote>>>;

struct StoppingSigner {
    signer: Box<dyn Signer>,
    signed: Signed,
    /// Stops at the first precommit for a block.
    stop: bool,
}

impl Signer for StoppingSigner {
    fn public_key(&mut self) -> Result<PublicKey, BoxError> {
        self.signer.public_key()
    }

    fn sign_vote(
        &mut self,
        chain_id: &str,
        vote: &mut Vote,
    ) -> Result<(), BoxError> {
        let locks =
            vote.vote_type == VoteType::Precommit && !vote.block_id.is_zero();
        if self.stop && locks {
            return Err("stopped before signing".into());
        }
        self.signer.sign_vote(chain_id, vote)?;
        self.signed.lock().unwrap().push(vote.clone());
        Ok(())
    }

    fn sign_proposal(
        &mut self,
        chain_id: &str,
        proposal: &mut Proposal,
    ) -> Result<(), BoxError> {
        self.signer.sign_proposal(chain_id, proposal)
    }
}

/// Starts the first validator. Its own messages wait in `own`.
fn start_first(net: &Four, signed: &Signed, stop: bool) -> Driver {
    let mut parts = net.homes[0].parts(false, Box::new(|_, _| {}));
    parts.signer = Some(Box::new(StoppingSigner {
        signer: parts.signer.take().unwrap(),
        signed: signed.clone(),
        stop,
    }));
    let (mut driver, _) =
        Driver::new(config(Duration::ZERO), net.state.clone(), parts).unwrap();
    driver.handle(Input::Start).unwrap();
    driver
}

/// The home of the proposer in round 1.
fn second_proposer(net: &Four) -> usize {
    let mut validators = net.state.validators.clone();
    validators.increment_proposer_priority(1);
    let proposer = validators.proposer().unwrap().address.clone();
    let is = |home: &Home| address(home)[..] == proposer[..];
    net.homes.iter().position(is).unwrap()
}

/// Another valid block, proposed in round 1 by `home`, with its parts.
fn rival(net: &Four, home: &Home) -> (Vec<Input>, BlockId) {
    let executor = home.parts(false, Box::new(|_, _| {})).executor;
    let block = executor
        .create_proposal(&net.state, None, address(home).into())
        .unwrap();
    executor.validate(&net.state, &block, true).unwrap();
    let parts = block.part_set();
    let id = BlockId {
        hash: block.hash(),
        parts: parts.header().clone(),
    };
    let mut proposal = Proposal {
        height: 1,
        round: 1,
        pol_round: -1,
        block_id: id.clone(),
        timestamp: Time::from_unix_nanos(1_700_000_002_000_000_000),
        signature: Bytes::new(),
    };
    home.signer()
        .sign_proposal(&net.state.chain_id, &mut proposal)
        .unwrap();
    let peer = || Some("peer".to_string());
    let mut inputs = vec![Input::Proposal {
        proposal,
        peer: peer(),
    }];
    for i in 0..parts.header().total {
        inputs.push(Input::BlockPart {
            height: 1,
            round: 1,
            part: Part::clone(parts.part(i).unwrap()),
            peer: peer(),
        });
    }
    (inputs, id)
}

/// Brings the first validator to its lock in round 0. The last input makes it
/// sign its precommit, which stays in `own`.
fn lock_first(driver: &mut Driver, net: &Four, with_claim: bool) -> BlockId {
    use VoteType::Prevote;
    let (proposal, parts, block) = net.proposal();
    fire(driver);
    driver.handle(proposal).unwrap();
    let last = if with_claim {
        // One validator votes twice. Its second vote is refused, and counts
        // when it comes again after a claim, which the log does not have.
        let other = vote(0, Prevote, 9).block_id;
        for input in [
            net.vote(1, Prevote, 0, &other),
            net.vote(1, Prevote, 0, &block),
            net.vote(2, Prevote, 0, &block),
            net.vote(3, Prevote, 0, &block),
        ] {
            driver.handle(input).unwrap();
        }
        fire(driver);
        let claim = Input::PeerMaj23 {
            height: 1,
            round: 0,
            vote_type: Prevote,
            block_id: block.clone(),
            peer: "peer".into(),
        };
        for input in parts.into_iter().chain([claim]) {
            driver.handle(input).unwrap();
        }
        net.vote(1, Prevote, 0, &block)
    } else {
        for part in parts {
            driver.handle(part).unwrap();
        }
        send_own(driver);
        driver.handle(net.vote(1, Prevote, 0, &block)).unwrap();
        net.vote(2, Prevote, 0, &block)
    };
    assert!(driver.own.is_empty());
    assert_eq!(lock(driver), (-1, None));
    driver.handle(last).unwrap();
    assert_eq!(lock(driver), (0, Some(block.clone())));
    block
}

/// Our vote as peers could get it: they are sent what `round_state` has.
fn sent(
    driver: &Driver,
    me: usize,
    kind: VoteType,
    round: i32,
) -> Option<BlockId> {
    let rs = driver.round_state.borrow();
    let votes = match kind {
        VoteType::Prevote => rs.votes.prevotes(round),
        VoteType::Precommit => rs.votes.precommits(round),
    };
    let ours = votes?.votes()[me].as_ref()?;
    Some(ours.block_id.clone())
}

fn stop_and_restart(stop: Stop, with_claim: bool) {
    use VoteType::{Precommit, Prevote};
    let case = format!("{stop:?}, with a claim: {with_claim}");
    let mut net = Four::new();
    if second_proposer(&net) == 0 {
        net.homes.swap(0, 1);
    }
    // While a validator runs, nobody else can use its key.
    let (me, proposer) = (net.index(0), second_proposer(&net));
    let signed = Signed::default();

    let mut driver = start_first(&net, &signed, stop == Stop::BeforeSigning);
    let block = lock_first(&mut driver, &net, with_claim);
    let precommits = || {
        let signed = signed.lock().unwrap();
        signed.iter().filter(|v| v.vote_type == Precommit).count()
    };
    if stop == Stop::BeforeSigning {
        assert!(driver.own.is_empty(), "{case}");
        assert_eq!(precommits(), 0, "{case}");
    } else {
        assert_eq!(driver.own.len(), 1, "{case}");
        assert_eq!(precommits(), 1, "{case}");
    }
    if stop == Stop::BeforeSending {
        // The first half of `handle`.
        let ours = record::from_input(&driver.own[0]).unwrap();
        driver.log.write_sync(ours).unwrap();
    }
    let logged = driver.read_log().unwrap().unwrap().iter().any(|input| {
        matches!(input, Input::Vote { vote, peer: None }
            if vote.vote_type == Precommit && vote.block_id == block)
    });
    assert_eq!(logged, stop == Stop::BeforeSending, "{case}");
    assert_eq!(sent(&driver, me, Precommit, 0), None, "{case}");
    drop(driver);

    let mut driver = start_first(&net, &signed, false);
    send_own(&mut driver);
    // Without the lock, the node may now want to precommit nil in round 0.
    if driver.machine.round_state().step < Step::Precommit {
        fire(&mut driver);
    }
    // The others are in round 1 and have not agreed on anything.
    let (inputs, other) = rival(&net, &net.homes[proposer]);
    assert_ne!(other, block);
    let nil = BlockId::default();
    for (by, id) in [(1, &other), (2, &nil), (3, &nil)] {
        driver.handle(net.vote(by, Prevote, 1, id)).unwrap();
    }
    assert_eq!(driver.machine.round_state().round, 1, "{case}");
    for input in inputs {
        driver.handle(input).unwrap();
    }
    send_own(&mut driver);

    let precommit = sent(&driver, me, Precommit, 0);
    let prevote = sent(&driver, me, Prevote, 1).expect(&case);
    if stop == Stop::BeforeSending {
        assert_eq!(precommit.as_ref(), Some(&block), "{case}");
    }
    // The rule: whoever has seen our precommit must not see us vote for another
    // block without newer +2/3 prevotes. If nobody has, the rival is allowed.
    if precommit.as_ref() == Some(&block) {
        assert_eq!(prevote, block, "{case}: left its locked block");
    } else {
        assert!(with_claim, "{case}: replay did not find the lock");
        assert_eq!(prevote, other, "{case}");
    }

    // One signature for each round and step, however often it was asked.
    let signed = signed.lock().unwrap();
    for a in signed.iter() {
        for b in signed.iter() {
            if (a.round, a.vote_type) == (b.round, b.vote_type) {
                assert_eq!(a, b, "{case}: signed twice");
            }
        }
    }
}

#[test]
fn stopped_before_signing_its_precommit() {
    stop_and_restart(Stop::BeforeSigning, false);
    stop_and_restart(Stop::BeforeSigning, true);
}

#[test]
fn stopped_before_logging_its_precommit() {
    stop_and_restart(Stop::BeforeLogging, false);
    stop_and_restart(Stop::BeforeLogging, true);
}

#[test]
fn stopped_before_sending_its_precommit() {
    stop_and_restart(Stop::BeforeSending, false);
    stop_and_restart(Stop::BeforeSending, true);
}
