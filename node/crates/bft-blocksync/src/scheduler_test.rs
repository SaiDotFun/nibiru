use std::time::Duration;

use crate::random::{Links, Millis, Queue, Rng};
use crate::*;

const NO_BLOCK: Duration = Duration::from_secs(30);

fn secs(s: u64) -> Duration {
    Duration::from_secs(s)
}

fn new(height: i64) -> Scheduler<&'static str, bool> {
    Scheduler::new(secs(0), height, NO_BLOCK)
}

fn requests(actions: &[Action<&'static str>]) -> Vec<(&'static str, i64)> {
    let request = |a: &Action<&'static str>| match a {
        Action::Request { peer, height } => Some((*peer, *height)),
        Action::Disconnect { .. } => None,
    };
    actions.iter().filter_map(request).collect()
}

fn dropped(actions: &[Action<&'static str>]) -> Vec<(&'static str, Reason)> {
    let disconnect = |a: &Action<&'static str>| match a {
        Action::Disconnect { peer, reason } => Some((*peer, *reason)),
        Action::Request { .. } => None,
    };
    actions.iter().filter_map(disconnect).collect()
}

#[test]
fn asks_two_peers_for_near_blocks_and_one_for_far_blocks() {
    let mut s = new(1);
    let mut asked = Vec::new();
    for peer in ["a", "b", "c", "d", "e", "f"] {
        asked.extend(requests(&s.status(secs(0), peer, 1, 1000)));
    }
    let peers_of = |h| asked.iter().filter(|(_, height)| *height == h).count();
    assert!((1..=50).all(|h| peers_of(h) == 2));
    assert!((51..=70).all(|h| peers_of(h) == 1));
    assert_eq!(asked.len(), 6 * MAX_PER_PEER);
}

#[test]
fn a_bad_block_is_fetched_from_another_peer() {
    let mut s = new(1);
    s.status(secs(0), "bad", 1, 2);
    assert!(s.pair(0).is_none());
    s.block(secs(1), &"bad", 1, 10, false);
    s.block(secs(1), &"bad", 2, 10, false);
    assert_eq!(s.pair(0), Some([(&"bad", &false), (&"bad", &false)]));
    assert!(requests(&s.status(secs(1), "good", 1, 2)).is_empty());

    let actions = s.rejected(secs(2), "bad");
    assert_eq!(dropped(&actions), [("bad", Reason::BadBlock)]);
    assert_eq!(requests(&actions), [("good", 1), ("good", 2)]);
    // Ignored until the ban ends.
    assert!(s.status(secs(61), "bad", 1, 2).is_empty());
    assert_eq!(
        requests(&s.status(secs(62), "bad", 1, 2)),
        [("bad", 1), ("bad", 2)]
    );
}

#[test]
fn a_silent_peer_is_replaced() {
    let mut s = new(1);
    s.status(secs(0), "silent", 1, 1);
    assert!(s.tick(secs(14)).is_empty());
    let actions = s.tick(secs(15));
    assert_eq!(
        actions,
        [Action::Disconnect {
            peer: "silent",
            reason: Reason::Silent
        }]
    );
    assert_eq!(requests(&s.status(secs(15), "b", 1, 1)), [("b", 1)]);
}

#[test]
fn an_unrequested_block_ends_the_connection_unless_it_is_late() {
    let mut s = new(5);
    s.status(secs(0), "a", 1, 6);
    s.block(secs(0), &"a", 5, 10, true);
    s.block(secs(0), &"a", 6, 10, true);
    s.applied(secs(0), 0, 0);
    assert!(s.block(secs(0), &"a", 5, 10, true).is_empty());
    assert_eq!(
        dropped(&s.block(secs(0), &"a", 900, 10, true)),
        [("a", Reason::Unrequested)]
    );
    s.status(secs(0), "b", 1, 6);
    assert_eq!(
        dropped(&s.block(secs(0), &"b", 4, 10, true)),
        [("b", Reason::Unrequested)]
    );
}

/// The caller applies a block while events go on.
#[test]
fn a_ban_during_apply_does_not_lose_the_height() {
    let mut s = new(1);
    s.status(secs(0), "a", 1, 3);
    s.block(secs(0), &"a", 1, 10, true);
    s.block(secs(0), &"a", 2, 10, true);
    assert!(s.pair(0).is_some());
    // A lower height than before breaks a rule.
    s.status(secs(0), "a", 1, 2);
    assert!(s.pair(0).is_none());
    s.applied(secs(0), 0, 0);
    s.check_bounds();
    assert_eq!(s.height(), 2);
    assert_eq!(
        requests(&s.status(secs(0), "b", 1, 3)),
        [("b", 2), ("b", 3)]
    );
}

#[test]
fn held_bytes_stop_the_window() {
    let mut s = new(1);
    let first = requests(&s.status(secs(0), "a", 1, 1000));
    assert_eq!(first.len(), MAX_PER_PEER);
    // Height 1 is missing, so nothing can be applied.
    assert!(s.block(secs(1), &"a", 2, MAX_BUFFERED, true).is_empty());
    assert!(requests(&s.status(secs(1), "b", 1, 1000))
        .iter()
        .all(|(_, h)| *h <= 20));
}

/// Go's `TestBlockPoolFollowsAdjacentPeerRanges`.
#[test]
fn follows_adjacent_ranges() {
    let mut s = new(10);
    let now = secs(0);
    s.status(now, "old", 1, 10);
    s.status(now, "recent", 12, 20);
    assert!(s.caught_up(now), "a gap leaves no successor for block 10");
    s.status(now, "bridge", 11, 11);
    assert!(!s.caught_up(now));
    s.peer_removed(now, &"bridge");
    assert!(s.caught_up(now));
    s.status(now, "successor", 11, 11);
    s.peer_removed(now, &"recent");
    assert!(!s.caught_up(now), "block 10 still has a successor");
    s.block(now, &"old", 10, 1, true);
    s.applied(now, 0, 0);
    assert!(s.caught_up(now), "block 11 has no successor");
}

#[test]
fn a_node_that_gets_no_blocks_hands_over_but_is_not_synced() {
    let mut s = new(1);
    assert!(!s.synced(), "no peers");
    s.status(secs(0), "a", 1, 1000);
    assert!(s.caught_up(secs(100)));
    assert!(!s.synced());
}

/// Go's `TestBlockPoolWaitsForFallbackWithOnlyPrunedPeers`,
/// `...HandsOffAtGenesisWithHeightZeroPeer` and `...BaseGreaterThanHeight`.
#[test]
fn hands_over_without_useful_peers() {
    let mut s = new(10);
    assert!(!s.caught_up(secs(100)), "no peers");
    s.status(secs(0), "pruned", 20, 30);
    assert!(!s.caught_up(secs(32)));
    assert!(s.caught_up(secs(33)));

    let mut s = new(1);
    s.status(secs(0), "impossible", 500, 100);
    assert!(!s.caught_up(secs(100)), "banned");
    s.status(secs(0), "genesis", 0, 0);
    assert!(s.caught_up(secs(0)));
}

#[derive(Clone, Copy, Debug, PartialEq)]
enum Behavior {
    Honest,
    /// Never answers.
    Silent,
    /// Sends blocks that fail their checks.
    Forges,
    /// Claims every height and has none.
    Boasts,
    /// Answers one request every 10 seconds.
    Trickles,
}

#[derive(Debug)]
enum Event {
    Connect(usize),
    Asked(usize, u32, i64),
    Answer(usize, u32, i64, Option<bool>),
    Tick,
}

const TARGET: i64 = 400;

/// Syncs to the target from random peers, of which peer 0 is honest. Returns
/// how long it took and a trace of every action.
fn sync(seed: u64) -> (Millis, Vec<String>) {
    use Behavior::*;
    let mut rng = Rng::new(seed);
    let count = rng.range(1, 9) as usize;
    let mut peers = vec![Honest];
    for _ in 1..count {
        peers.push(
            [Honest, Silent, Forges, Boasts, Trickles][rng.range(0, 5) as usize],
        );
    }
    let mut links = Links {
        max_delay: rng.range(20, 400),
        loss_per_mille: rng.range(0, 30),
        rng: Rng::new(rng.next()),
    };
    // Messages of an earlier connection are not delivered.
    let mut connection = vec![0; count];
    let mut busy_until = vec![0; count];
    let mut queue = Queue::new();
    (0..count).for_each(|p| queue.push(rng.range(0, 5000), Event::Connect(p)));
    queue.push(0, Event::Tick);
    let mut s = Scheduler::new(Duration::ZERO, 1, NO_BLOCK);
    let mut trace = Vec::new();

    while let Some(event) = queue.pop() {
        let at = queue.now();
        assert!(
            at < 600_000,
            "seed {seed}: stuck at height {} with {peers:?}",
            s.height()
        );
        let now = Duration::from_millis(at);
        let mut actions = match event {
            Event::Connect(p) => {
                let height = if peers[p] == Boasts { i64::MAX } else { TARGET };
                s.status(now, p, 1, height)
            }
            Event::Asked(p, c, _) if c != connection[p] => continue,
            Event::Asked(p, c, height) => {
                let wait = match peers[p] {
                    Silent => continue,
                    Trickles => {
                        busy_until[p] = at.max(busy_until[p]) + 10_000;
                        busy_until[p] - at
                    }
                    _ => 0,
                };
                let block = (peers[p] != Boasts).then_some(peers[p] != Forges);
                if let Some(delay) = links.delay() {
                    queue.push(wait + delay, Event::Answer(p, c, height, block));
                }
                continue;
            }
            Event::Answer(p, c, ..) if c != connection[p] => continue,
            Event::Answer(p, _, height, Some(good)) => {
                s.block(now, &p, height, 1000, (height, good))
            }
            Event::Answer(p, _, height, None) => s.no_block(now, &p, height),
            Event::Tick => {
                queue.push(100, Event::Tick);
                s.tick(now)
            }
        };
        while let Some([(&from, &first), (&after, &second)]) = s.pair(0) {
            assert_eq!(
                (first.0, second.0),
                (s.height(), s.height() + 1),
                "seed {seed}"
            );
            // A forged block does not prove the one before it.
            if !second.1 {
                actions.extend(s.rejected(now, after));
            } else if first.1 {
                let time = i128::from(first.0) * 1_000_000_000;
                s.applied(now, time, time + 3_600_000_000_000);
            } else {
                actions.extend(s.rejected(now, from));
            }
        }
        actions.extend(s.tick(now));
        s.check_bounds();
        for action in actions {
            trace.push(format!("{at} {action:?}"));
            match action {
                Action::Request { peer, height } => {
                    if let Some(delay) = links.delay() {
                        queue.push(
                            delay,
                            Event::Asked(peer, connection[peer], height),
                        );
                    }
                }
                Action::Disconnect { peer, .. } => {
                    connection[peer] += 1;
                    busy_until[peer] = 0;
                    queue.push(1000, Event::Connect(peer));
                    // A banned peer comes back only when it reports again.
                    queue.push(61_000, Event::Connect(peer));
                }
            }
        }
        if s.height() == TARGET {
            return (at, trace);
        }
    }
    unreachable!("ticks never end")
}

/// In both, silent peers returned after each timeout and were asked first, so
/// that the honest peer was never asked for the next height.
#[test]
fn returning_peers_cannot_keep_a_height() {
    for seed in [2, 145] {
        let (took, _) = sync(seed);
        assert!(took < 120_000, "seed {seed} took {took} ms");
    }
}

#[test]
fn syncs_past_faulty_peers() {
    // A panic shows the name of its thread.
    std::thread::scope(|scope| {
        for seed in 0..200 {
            std::thread::Builder::new()
                .name(format!("seed {seed}"))
                .spawn_scoped(scope, move || sync(seed))
                .unwrap();
        }
    });
}

#[test]
fn a_seed_replays_exactly() {
    for seed in 0..10 {
        assert_eq!(sync(seed), sync(seed));
    }
}
