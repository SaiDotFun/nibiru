//! A random plan of faults, fixed by the seed before the run starts.

use crate::net::{LinkFaults, Millis};
use crate::rng::Rng;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum NetFault {
    Links(LinkFaults),
    Partition,
    Join,
    /// The node loses everything it did not write to disk.
    Crash(usize, CrashAt),
    Restart(usize),
}

/// Where a crash strikes.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum CrashAt {
    /// Between two inputs.
    Once,
    /// After this many more writes, signatures and commit steps.
    AnyStep(u64),
    /// After this many more steps of committing a block.
    CommitStep(u64),
}

/// Faults before `heal_at`, in time order.
pub fn random(
    rng: &mut Rng,
    nodes: usize,
    heal_at: Millis,
) -> Vec<(Millis, NetFault)> {
    let mut plan = Vec::new();

    let mut at = 0;
    while at < heal_at {
        plan.push((at, NetFault::Links(random_links(rng))));
        at += rng.range(500, 5_000);
    }

    at = rng.range(0, 3_000);
    while at < heal_at {
        plan.push((at, NetFault::Partition));
        at += rng.range(100, 5_000);
        plan.push((at, NetFault::Join));
        at += rng.range(100, 5_000);
    }

    for node in 0..nodes {
        at = rng.range(0, 10_000);
        while at < heal_at {
            let strikes = match rng.index(3) {
                0 => CrashAt::Once,
                1 => CrashAt::AnyStep(rng.range(0, 40)),
                _ => CrashAt::CommitStep(rng.range(0, 8)),
            };
            plan.push((at, NetFault::Crash(node, strikes)));
            at += rng.range(1, 4_000);
            plan.push((at, NetFault::Restart(node)));
            at += rng.range(100, 10_000);
        }
    }

    plan.retain(|&(at, _)| at < heal_at);
    // Stable, so faults planned for the same moment keep a fixed order.
    plan.sort_by_key(|&(at, _)| at);
    plan
}

fn random_links(rng: &mut Rng) -> LinkFaults {
    let min_delay = rng.range(1, 100);
    LinkFaults {
        min_delay,
        max_delay: min_delay + rng.range(0, 1_500),
        loss_per_mille: rng.range(0, 400),
        duplicate_per_mille: rng.range(0, 200),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn faults_are_in_order_and_before_healing() {
        const HEAL_AT: Millis = 20_000;
        for seed in 0..200 {
            let plan = random(&mut Rng::new(seed), 4, HEAL_AT);
            assert!(plan.is_sorted_by_key(|&(at, _)| at), "seed {seed}");
            assert!(plan.iter().all(|&(at, _)| at < HEAL_AT), "seed {seed}");
        }
    }
}
