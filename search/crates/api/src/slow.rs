//! Logs which kinds of searches reach the time limit, without their values.

use std::sync::Mutex;
use std::time::{Duration, Instant};

use nibiru_search_query::{parse, AttributeFilter, Op};
use serde_json::Value;

use crate::args::Args;

const PAUSE: Duration = Duration::from_secs(1);
const MAX_SHAPE: usize = 512;

#[derive(Default)]
pub(crate) struct SlowLog {
    last: Mutex<Option<Instant>>,
    #[cfg(test)]
    pub lines: Mutex<Vec<String>>,
}

impl SlowLog {
    /// Writes at most one line per second and drops the others.
    pub fn write(&self, method: &str, shape: impl FnOnce() -> Vec<String>) {
        let mut last = self.last.lock().unwrap_or_else(|e| e.into_inner());
        if last.is_some_and(|at| at.elapsed() < PAUSE) {
            return;
        }
        *last = Some(Instant::now());
        // Keys come from the client, so they must not start a new line.
        let shape = shape().join(" AND ");
        let shape: String = shape.escape_debug().take(MAX_SHAPE).collect();
        let line = format!("time limit reached: {method}: {shape}");
        eprintln!("{line}");
        #[cfg(test)]
        self.lines.lock().unwrap().push(line);
    }

    #[cfg(test)]
    pub fn forget_pause(&self) {
        *self.last.lock().unwrap() = None;
    }
}

/// The keys and operators of a call to one of the search methods.
pub(crate) fn shape(method: &str, args: &Args) -> Vec<String> {
    let mut parts = Vec::new();
    if let Ok(Some(query)) = args.string("query") {
        for c in parse(&query).unwrap_or_default() {
            parts.push(format!("{} {}", c.tag, operator(c.op)));
        }
    } else if method == "tx" {
        parts.push("tx.hash =".into());
    } else if method == "event_search" {
        let filter = args.event_filter("filter").ok().flatten().unwrap_or_default();
        heights(&mut parts, "height", filter.min_height, filter.max_height);
        if !filter.phases.is_empty() {
            parts.push("phase =".into());
        }
        event(&mut parts, &filter.kind, &filter.attributes);
    } else {
        let filter = args.tx_filter("filter").ok().flatten().unwrap_or_default();
        if !filter.hash.is_empty() {
            parts.push("tx.hash =".into());
        }
        heights(&mut parts, "tx.height", filter.min_height, filter.max_height);
        for group in &filter.events {
            event(&mut parts, &group.kind, &group.attributes);
        }
    }
    parts
}

/// The fields of an `eth_getLogs` filter. Only known names are written.
pub(crate) fn eth_shape(params: &Value) -> Vec<String> {
    let filter = &params[0];
    let mut parts: Vec<String> = ["blockHash", "fromBlock", "toBlock", "address"]
        .into_iter()
        .filter(|name| !filter[*name].is_null())
        .map(String::from)
        .collect();
    let topics = filter["topics"].as_array().map_or(&[][..], Vec::as_slice);
    let set = topics.iter().take(4).enumerate().filter(|(_, topic)| !topic.is_null());
    parts.extend(set.map(|(i, _)| format!("topics[{i}]")));
    parts
}

fn heights(parts: &mut Vec<String>, name: &str, min: i64, max: i64) {
    if min > 0 {
        parts.push(format!("{name} >="));
    }
    if max > 0 {
        parts.push(format!("{name} <="));
    }
}

fn event(parts: &mut Vec<String>, kind: &str, attributes: &[AttributeFilter]) {
    let kind = if kind.is_empty() { "*" } else { kind };
    if attributes.is_empty() {
        parts.push(kind.into());
    }
    for a in attributes {
        let operator = match (&a.eq, &a.json_string_eq) {
            (Some(_), _) => "=",
            (_, Some(_)) => "= JSON",
            _ => "EXISTS",
        };
        parts.push(format!("{kind}.{} {operator}", a.key));
    }
}

fn operator(op: Op) -> &'static str {
    match op {
        Op::Eq => "=",
        Op::Lt => "<",
        Op::Le => "<=",
        Op::Gt => ">",
        Op::Ge => ">=",
        Op::Contains => "CONTAINS",
        Op::Exists => "EXISTS",
    }
}
