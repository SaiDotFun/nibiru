//! Each seed runs twice: with answers at once and with slow answers.
//!
//! `nibiru-bft-sim SEED` prints the trace of the run that fails, or else of the
//! first.
//! `nibiru-bft-sim shrink SEED` cuts a failing seed's faults, then prints its
//! trace.
//! `nibiru-bft-sim FIRST END` runs the seeds in between on every core.

use std::process::ExitCode;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Mutex;

use nibiru_bft_sim::{run, shrink, Scenario, Seen, SITUATIONS};

fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let args: Vec<&str> = args.iter().map(String::as_str).collect();
    let seed = |text: &str| text.parse::<u64>().ok();
    match args[..] {
        ["shrink", s] if seed(s).is_some() => {
            let both = Scenario::both(seed(s).unwrap_or_default());
            match both.iter().find_map(shrink) {
                Some((smallest, _)) => one(&smallest),
                None => {
                    println!("seed {s} does not fail");
                    ExitCode::SUCCESS
                }
            }
        }
        [s] if seed(s).is_some() => {
            let both = Scenario::both(seed(s).unwrap_or_default());
            one(both
                .iter()
                .find(|s| run(s, false).is_err())
                .unwrap_or(&both[0]))
        }
        [first, end] => match (seed(first), seed(end)) {
            (Some(first), Some(end)) if first < end => many(first, end),
            _ => usage(),
        },
        _ => usage(),
    }
}

fn usage() -> ExitCode {
    eprintln!("usage: nibiru-bft-sim SEED | shrink SEED | FIRST END");
    ExitCode::from(2)
}

fn one(scenario: &Scenario) -> ExitCode {
    eprintln!("{scenario:#?}");
    match run(scenario, true) {
        Ok(report) => {
            println!("{report:?}");
            ExitCode::SUCCESS
        }
        Err(failure) => {
            println!("{failure}");
            ExitCode::FAILURE
        }
    }
}

fn many(first: u64, end: u64) -> ExitCode {
    let (next, failed) = (AtomicU64::new(first), AtomicU64::new(0));
    let seen = Mutex::new(Seen::new());
    let threads = std::thread::available_parallelism().map_or(1, |n| n.get());
    std::thread::scope(|scope| {
        for _ in 0..threads {
            scope.spawn(|| loop {
                let seed = next.fetch_add(1, Ordering::Relaxed);
                if seed >= end {
                    break;
                }
                for scenario in Scenario::both(seed) {
                    match run(&scenario, false) {
                        Ok(report) => {
                            let mut seen =
                                seen.lock().unwrap_or_else(|e| e.into_inner());
                            for (situation, times) in report.seen {
                                *seen.entry(situation).or_insert(0) += times;
                            }
                        }
                        Err(failure) => {
                            println!("{failure}");
                            failed.fetch_add(1, Ordering::Relaxed);
                        }
                    }
                }
            });
        }
    });
    let seen = seen.into_inner().unwrap_or_else(|e| e.into_inner());
    for situation in SITUATIONS {
        println!("{:>10} {situation}", seen.get(situation).unwrap_or(&0));
    }
    let failed = failed.into_inner();
    println!("{} seeds, two runs each, {failed} failed", end - first);
    if failed == 0 {
        ExitCode::SUCCESS
    } else {
        ExitCode::FAILURE
    }
}
