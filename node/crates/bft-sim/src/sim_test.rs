use crate::schedule::{CrashAt, NetFault};
use crate::{run, shrink, Fault, Kind, Report, Scenario, SITUATIONS};

fn passes(scenario: &Scenario) -> Report {
    run(scenario, false)
        .unwrap_or_else(|failure| panic!("{failure}\n{scenario:?}"))
}

#[test]
fn random_seeds_agree_and_make_progress() {
    let reports: Vec<_> = (0..30)
        .flat_map(Scenario::both)
        .map(|scenario| passes(&scenario))
        .collect();
    for situation in SITUATIONS {
        let reached = reports.iter().any(|r| r.seen.contains_key(situation));
        assert!(reached, "no run reached: {situation}");
    }
}

/// Seeds that found a fault once.
#[test]
fn seeds_that_failed_before_pass() {
    for scenario in [16, 605].into_iter().flat_map(Scenario::both) {
        passes(&scenario);
    }
}

#[test]
fn a_seed_replays_exactly() {
    for seed in 0..5 {
        let scenario = Scenario::random(seed);
        assert_eq!(run(&scenario, false), run(&scenario, false), "seed {seed}");
    }
    assert_ne!(
        passes(&Scenario::random(0)).trace,
        passes(&Scenario::random(1)).trace
    );
}

#[test]
fn each_fault_alone_is_survived() {
    for fault in [Fault::Silent, Fault::Twins, Fault::Equivocator] {
        for seed in 0..5 {
            passes(&Scenario::new(seed, vec![1; 4], vec![(0, fault)]));
        }
    }
}

/// Every validator crashes when it gets to the same step. With two of four
/// down there is no quorum, so the others may not get there, and the chain can
/// go on only from what the crashed ones recover.
#[test]
fn recovers_from_a_crash_at_each_commit_step() {
    for step in 0..8 {
        let mut scenario = Scenario::new(step, vec![1; 4], vec![]);
        scenario.net_faults = (0..4)
            .map(|node| {
                (1_000, NetFault::Crash(node, CrashAt::CommitStep(step)))
            })
            .chain((0..4).map(|node| (5_000, NetFault::Restart(node))))
            .collect();
        assert!(passes(&scenario).crashes >= 2, "step {step}");
    }
}

fn too_many_twins(seed: u64) -> Scenario {
    Scenario::new(seed, vec![1; 4], vec![(0, Fault::Twins), (1, Fault::Twins)])
}

/// The checks can fail: with half of the power on twins, a partition lets both
/// sides decide. The shrinker then keeps only faults that matter.
#[test]
fn too_many_twins_fork_and_shrink() {
    let forks =
        |s: &Scenario| run(s, false).is_err_and(|f| f.kind == Kind::Fork);
    let scenario = (0..100)
        .map(too_many_twins)
        .find(forks)
        .expect("no seed forks");
    let (smallest, failure) = shrink(&scenario).expect("it fails");
    assert_eq!(failure.kind, Kind::Fork);
    assert!(smallest.net_faults.len() < scenario.net_faults.len());
    for i in 0..smallest.net_faults.len() {
        let mut fewer = smallest.clone();
        fewer.net_faults.remove(i);
        assert!(!forks(&fewer), "fault {i} is not needed: {smallest:?}");
    }
}

/// The progress check can fail: a third of the power is missing.
#[test]
fn too_many_silent_validators_stall() {
    let scenario = Scenario::new(0, vec![1; 3], vec![(0, Fault::Silent)]);
    assert_eq!(run(&scenario, false).unwrap_err().kind, Kind::Stall);
}
