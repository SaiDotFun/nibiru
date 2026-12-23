//! Cuts the faults of a failing run down to those it needs.

use crate::scenario::Scenario;
use crate::sim::{run, Failure};

/// Removes network faults while the run still fails in the same way. Leaving
/// out any single one of the faults that remain makes the failure go away or
/// change its kind. `None` if the scenario does not fail.
pub fn shrink(scenario: &Scenario) -> Option<(Scenario, Failure)> {
    let mut failure = run(scenario, false).err()?;
    let mut best = scenario.clone();
    let mut chunk = best.net_faults.len().div_ceil(2).max(1);
    loop {
        let mut removed = false;
        let mut start = 0;
        while start < best.net_faults.len() {
            let mut smaller = best.clone();
            let end = (start + chunk).min(best.net_faults.len());
            smaller.net_faults.drain(start..end);
            match run(&smaller, false) {
                Err(same) if same.kind == failure.kind => {
                    (best, failure) = (smaller, same);
                    removed = true;
                }
                _ => start = end,
            }
        }
        if chunk > 1 {
            chunk = chunk.div_ceil(2);
        } else if !removed {
            return Some((best, failure));
        }
    }
}
