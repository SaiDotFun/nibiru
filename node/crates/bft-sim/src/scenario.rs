//! What one run looks like. The seed fixes all of it.

use std::time::Duration;

use nibiru_bft_consensus::Config;

use crate::net::Millis;
use crate::rng::Rng;
use crate::schedule::{self, NetFault};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Fault {
    /// Never starts.
    Silent,
    /// Two correct nodes run with the same key and do not know of each other.
    Twins,
    /// Signs different votes and proposals for different peers.
    Equivocator,
}

#[derive(Clone, Debug)]
pub struct Scenario {
    pub seed: u64,
    /// Voting power of each validator.
    pub powers: Vec<i64>,
    /// Faulty validators by index.
    pub faulty: Vec<(usize, Fault)>,
    /// Nodes that follow without a validator key.
    pub observers: usize,
    /// 0 turns vote extensions off.
    pub extensions_from: i64,
    /// Answer `CheckProposal` and `VerifyExtension` later, with other inputs
    /// in between.
    pub slow_answers: bool,
    /// Network faults and crashes in time order, all before `heal_at`.
    pub net_faults: Vec<(Millis, NetFault)>,
    /// From here on links are healthy and every node runs.
    pub heal_at: Millis,
    /// Heights every running node must add after the network heals.
    pub heights_after_heal: i64,
    pub config: Config,
}

impl Scenario {
    /// Faulty validators hold less than one third of the voting power.
    pub fn random(seed: u64) -> Self {
        let mut rng = Rng::new(seed);
        let powers: Vec<i64> = (0..rng.range(4, 8))
            .map(|_| rng.range(1, 11) as i64)
            .collect();
        let total: i64 = powers.iter().sum();
        let mut faulty = Vec::new();
        let mut faulty_power = 0;
        for (validator, power) in powers.iter().enumerate() {
            if (faulty_power + power) * 3 < total && rng.chance(600) {
                faulty_power += power;
                let kinds = [Fault::Silent, Fault::Twins, Fault::Equivocator];
                faulty.push((validator, kinds[rng.index(kinds.len())]));
            }
        }
        Self::new(seed, powers, faulty)
    }

    /// The seed with answers at once and with slow answers. Each hides faults
    /// that the other finds.
    pub fn both(seed: u64) -> [Self; 2] {
        [false, true].map(|slow_answers| Self {
            slow_answers,
            ..Self::random(seed)
        })
    }

    /// Chosen validators and faults, and the rest from the seed.
    pub fn new(
        seed: u64,
        powers: Vec<i64>,
        faulty: Vec<(usize, Fault)>,
    ) -> Self {
        // Not the stream that chose the validators.
        let mut rng = Rng::new(!seed);
        let observers = rng.index(2);
        let twins = faulty
            .iter()
            .filter(|(_, fault)| *fault == Fault::Twins)
            .count();
        let silent = faulty
            .iter()
            .filter(|(_, fault)| *fault == Fault::Silent)
            .count();
        let nodes = powers.len() + twins - silent + observers;
        let heal_at = 30_000;
        Self {
            seed,
            net_faults: schedule::random(&mut rng, nodes, heal_at),
            powers,
            faulty,
            observers,
            extensions_from: rng.range(0, 4) as i64,
            slow_answers: rng.chance(500),
            heal_at,
            heights_after_heal: 5,
            config: config(rng.chance(300)),
        }
    }
}

/// Go's default timeouts with a shorter wait between heights.
fn config(skip_timeout_commit: bool) -> Config {
    let ms = Duration::from_millis;
    Config {
        timeout_propose: ms(3_000),
        timeout_propose_delta: ms(500),
        timeout_prevote: ms(1_000),
        timeout_prevote_delta: ms(500),
        timeout_precommit: ms(1_000),
        timeout_precommit_delta: ms(500),
        timeout_commit: ms(200),
        skip_timeout_commit,
        create_empty_blocks: true,
        create_empty_blocks_interval: Duration::ZERO,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn random_faults_stay_below_one_third() {
        for seed in 0..2_000 {
            let scenario = Scenario::random(seed);
            let faulty: i64 = scenario
                .faulty
                .iter()
                .map(|&(v, _)| scenario.powers[v])
                .sum();
            assert!(faulty * 3 < scenario.powers.iter().sum(), "seed {seed}");
        }
    }
}
