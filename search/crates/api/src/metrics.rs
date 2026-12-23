//! What a monitoring system reads, in the Prometheus text format.

use std::collections::BTreeMap;
use std::fmt::Write;
use std::sync::atomic::{AtomicU64, Ordering::Relaxed};

use nibiru_search_codec::gaps;
use nibiru_search_store::Engine;
use nibiru_search_types::{Result, SearchStore};

use crate::eth;
use crate::methods::{Api, METHODS};
use crate::server::{BUSY, REPLIES_FULL, TIME_LIMIT};

const COUNTERS: [(&str, &str); 5] = [
    ("requests", "Calls of a method."),
    (
        "not_indexed",
        "Calls refused because they need a height that is not indexed.",
    ),
    ("time_limit", "Calls stopped at --search-seconds."),
    (
        "busy",
        "Calls refused because all --max-searches places were taken.",
    ),
    (
        "replies_full",
        "Calls refused because the replies being sent used all their memory.",
    ),
];

/// Counters for each method the service has, in the order of `COUNTERS`. Names
/// from clients never add one.
pub(crate) struct Calls(BTreeMap<&'static str, [AtomicU64; COUNTERS.len()]>);

impl Default for Calls {
    fn default() -> Self {
        let names = METHODS.iter().map(|m| m.name).chain(eth::names());
        Calls(names.map(|name| (name, Default::default())).collect())
    }
}

impl Calls {
    /// Counts a call that ended, with the message of its error. The call of a
    /// client that left is dropped before that.
    pub fn count(&self, method: &str, error: Option<&str>) {
        self.add(method, 0);
        if let Some(error) = error {
            self.refuse(method, error);
        }
    }

    /// Counts why a call was refused, by the message. Some messages start with a
    /// key from the client, but a key has no spaces, so it cannot look like these.
    pub fn refuse(&self, method: &str, error: &str) {
        let reason = match error {
            TIME_LIMIT => 2,
            BUSY => 3,
            REPLIES_FULL => 4,
            e if e.starts_with("heights ") && e.contains(" are not indexed") => {
                1
            }
            _ => return,
        };
        self.add(method, reason);
    }

    fn add(&self, method: &str, counter: usize) {
        if let Some(counters) = self.0.get(method) {
            counters[counter].fetch_add(1, Relaxed);
        }
    }
}

pub(crate) fn text<E: Engine>(api: &Api<E>, calls: &Calls) -> Result<String> {
    let (own, evm) = (api.store.coverage()?, api.evm.coverage()?);
    let head =
        |covered: &[(u64, u64)]| covered.last().map_or(0, |range| range.1);
    let node = api.progress.latest.load(Relaxed);
    let missing = |covered: &[(u64, u64)]| -> u64 {
        gaps(covered, api.first_height, node.max(head(&own)))
            .map(|(from, to)| to - from + 1)
            .sum()
    };
    let mut out = String::new();
    let mut gauge = |name: &str, help: &str, value: u64| {
        let name = format!("nibiru_search_{name}");
        let _ = writeln!(
            out,
            "# HELP {name} {help}\n# TYPE {name} gauge\n{name} {value}"
        );
    };
    gauge("indexed_height", "Highest indexed height.", head(&own));
    gauge(
        "missing_heights",
        "Heights up to the node's that are not indexed.",
        missing(&own),
    );
    gauge(
        "evm_indexed_height",
        "Highest height in the Ethereum index.",
        head(&evm),
    );
    gauge(
        "evm_missing_heights",
        "The same for the Ethereum index.",
        missing(&evm),
    );
    // Left out while it is unknown, since zero would look like a height.
    if node > 0 {
        gauge(
            "node_height",
            "Highest height the node can serve, one below its newest.",
            node,
        );
    }
    for (i, (name, help)) in COUNTERS.iter().enumerate() {
        let name = format!("nibiru_search_{name}_total");
        let _ = writeln!(out, "# HELP {name} {help}\n# TYPE {name} counter");
        for (method, counters) in &calls.0 {
            let _ = writeln!(
                out,
                "{name}{{method=\"{method}\"}} {}",
                counters[i].load(Relaxed)
            );
        }
    }
    Ok(out)
}
