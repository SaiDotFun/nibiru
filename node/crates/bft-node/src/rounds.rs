//! How long rounds, steps and prevotes take, measured like in the Go node, but
//! for one thing: for a new proposal this node signs its prevote in the step
//! `Prevote`, and a Go node still in `Propose`. With a slow disk, compare the
//! sum of the two steps.

use std::sync::Arc;
use std::time::{Instant, SystemTime, UNIX_EPOCH};

use nibiru_bft_consensus::{Event, RoundState, Step};
use nibiru_bft_types::Time;

use crate::metrics::Metrics;

/// Hears what consensus does. The newest state alone is not enough, because it
/// can skip a step.
pub struct Rounds {
    metrics: Arc<Metrics>,
    last: Option<Last>,
}

struct Last {
    round: i32,
    step: Step,
    /// When round 0 of the height begins.
    start_time: Time,
    /// When this node entered the step.
    since: Instant,
}

impl Rounds {
    pub fn new(metrics: Arc<Metrics>) -> Self {
        Self {
            metrics,
            last: None,
        }
    }

    pub fn hear(&mut self, state: &RoundState, event: &Event) {
        match *event {
            Event::NewRoundStep { round, step, .. } => {
                self.enter(round, step, state.start_time)
            }
            Event::NewRound { round, .. } => {
                self.enter(round, Step::NewRound, state.start_time)
            }
            _ => {}
        }
        // Votes still come while parts of the block are missing. The last time
        // is just before the block runs.
        if state.step == Step::Commit {
            self.show_delays(state);
        }
    }

    fn enter(&mut self, round: i32, step: Step, start_time: Time) {
        let mut next = Last {
            round,
            step,
            start_time,
            since: Instant::now(),
        };
        if let Some(last) = &self.last {
            // Like Go, from the start of the height, also for a later round.
            if round != last.round || (round == 0 && step == Step::NewRound) {
                self.metrics.rounds.set(last.round.into());
                self.metrics
                    .round_duration_seconds
                    .observe(seconds(last.start_time, now()));
            }
            if step == last.step {
                next.since = last.since;
            } else {
                self.metrics
                    .step_duration_seconds
                    .with_label_values(&[format!("{:?}", last.step)])
                    .observe(last.since.elapsed().as_secs_f64());
            }
        }
        self.last = Some(next);
    }

    fn show_delays(&self, state: &RoundState) {
        let (Some(proposal), Some(prevotes), Some(proposer)) = (
            &state.proposal,
            state.votes.prevotes(state.round),
            state.validators.proposer(),
        ) else {
            return;
        };
        let votes = state.validators.validators().iter().zip(prevotes.votes());
        let votes = votes
            .filter_map(|(validator, vote)| {
                Some((vote.as_ref()?.timestamp, validator.voting_power))
            })
            .collect();
        let total = state.validators.total_voting_power();
        let (quorum, full) = delays(proposal.timestamp, votes, total);
        let proposer = &[hex::encode_upper(&proposer.address)];
        if let Some(quorum) = quorum {
            self.metrics
                .quorum_prevote_delay
                .with_label_values(proposer)
                .set(quorum);
        }
        if let Some(full) = full {
            self.metrics
                .full_prevote_delay
                .with_label_values(proposer)
                .set(full);
        }
    }
}

/// Seconds from the proposal to the vote that made +2/3, and to the last vote
/// if all validators voted. `votes` have a time and a power.
fn delays(
    proposed: Time,
    mut votes: Vec<(Time, i64)>,
    total: i64,
) -> (Option<f64>, Option<f64>) {
    votes.sort_by_key(|(time, _)| time.unix_nanos());
    let (mut quorum, mut full, mut seen) = (None, None, 0);
    for (time, power) in votes {
        seen += power;
        if quorum.is_none() && seen > total * 2 / 3 {
            quorum = Some(seconds(proposed, time));
        }
        if seen == total {
            full = Some(seconds(proposed, time));
        }
    }
    (quorum, full)
}

fn seconds(from: Time, to: Time) -> f64 {
    (to.unix_nanos() - from.unix_nanos()) as f64 / 1e9
}

fn now() -> Time {
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_nanos());
    Time::from_unix_nanos(i64::try_from(nanos).unwrap_or(i64::MAX))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn at(seconds: i64) -> Time {
        Time::new(seconds, 0).unwrap()
    }

    #[test]
    fn delays_run_from_the_proposal_to_the_votes() {
        let votes = vec![(at(14), 10), (at(11), 10), (at(12), 10)];
        assert_eq!(delays(at(10), votes, 30), (Some(4.0), Some(4.0)));
        let votes = vec![(at(14), 10), (at(11), 10), (at(12), 11)];
        assert_eq!(delays(at(10), votes, 31), (Some(2.0), Some(4.0)));
        let votes = vec![(at(11), 10), (at(12), 11)];
        assert_eq!(delays(at(10), votes, 31), (Some(2.0), None));
        let votes = vec![(at(11), 10)];
        assert_eq!(delays(at(10), votes, 31), (None, None));
    }

    #[test]
    fn measures_a_height_that_needs_a_second_round() {
        use Step::*;
        let metrics = Arc::new(Metrics::new("cometbft", "rounds-1").unwrap());
        let mut rounds = Rounds::new(metrics.clone());
        let start =
            Time::from_unix_nanos((now().unix_nanos() - 5_000_000_000) as i64);
        for (round, step) in [
            (0, NewHeight),
            (0, NewRound),
            (0, Propose),
            (0, Prevote),
            (0, Precommit),
            // Again, when the wait for more precommits begins.
            (0, Precommit),
            (1, NewRound),
            (1, Propose),
        ] {
            rounds.enter(round, step, start);
        }
        // The first round ended after 5 s, and so did the wait before it.
        assert_eq!(metrics.rounds.get(), 0);
        assert_eq!(metrics.round_duration_seconds.get_sample_count(), 2);
        let sum = metrics.round_duration_seconds.get_sample_sum();
        assert!((10.0..11.0).contains(&sum), "{sum}");

        // The block comes in round 1, and the next height begins.
        rounds.enter(1, Commit, start);
        rounds.enter(0, NewHeight, now());
        assert_eq!(metrics.rounds.get(), 1);
        rounds.enter(0, NewRound, now());
        assert_eq!(metrics.rounds.get(), 0);
        assert_eq!(metrics.round_duration_seconds.get_sample_count(), 4);

        let steps = |step: &str| {
            metrics
                .step_duration_seconds
                .with_label_values(&[step])
                .get_sample_count()
        };
        assert_eq!(steps("NewHeight"), 2);
        assert_eq!(steps("NewRound"), 2);
        assert_eq!(steps("Precommit"), 1);
        assert_eq!(steps("Commit"), 1);
    }
}
