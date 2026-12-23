//! Logs which kinds of searches reach the time limit, without their values.

use nibiru_search_query::{parse, AttributeFilter, Op};
use serde_json::Value;

use crate::args::Args;
use crate::pause::OncePerSecond;

const MAX_SHAPE: usize = 512;

#[derive(Default)]
pub(crate) struct SlowLog {
    pub limit: OncePerSecond,
    #[cfg(test)]
    pub lines: std::sync::Mutex<Vec<String>>,
}

impl SlowLog {
    /// Writes at most one line per second and drops the others.
    pub fn write(&self, method: &str, shape: impl FnOnce() -> Vec<String>) {
        if !self.limit.allows() {
            return;
        }
        // Keys come from the client, so they must not start a new line.
        let shape = shape().join(" AND ");
        let shape: String = shape.escape_debug().take(MAX_SHAPE).collect();
        let line = format!("time limit reached: {method}: {shape}");
        eprintln!("{line}");
        #[cfg(test)]
        self.lines.lock().unwrap().push(line);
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
        let filter = args
            .event_filter("filter")
            .ok()
            .flatten()
            .unwrap_or_default();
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
        heights(
            &mut parts,
            "tx.height",
            filter.min_height,
            filter.max_height,
        );
        for group in &filter.events {
            event(&mut parts, &group.kind, &group.attributes);
        }
    }
    parts
}

/// The fields of an `eth_getLogs` filter. Only known names are written.
pub(crate) fn eth_shape(params: &Value) -> Vec<String> {
    let filter = &params[0];
    let mut parts: Vec<String> =
        ["blockHash", "fromBlock", "toBlock", "address"]
            .into_iter()
            .filter(|name| !filter[*name].is_null())
            .map(String::from)
            .collect();
    let topics = filter["topics"].as_array().map_or(&[][..], Vec::as_slice);
    let set = topics
        .iter()
        .take(4)
        .enumerate()
        .filter(|(_, topic)| !topic.is_null());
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
