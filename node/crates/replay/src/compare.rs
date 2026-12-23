use std::collections::HashMap;
use std::fmt::{self, Debug};

use nibiru_node_abci::abci::{Event, ExecTxResult, ResponseFinalizeBlock};
use nibiru_node_store::split_store_key;
use prost::{bytes::Bytes, Message};

use crate::trace::Records;

/// The gas of a transaction that failed before it had a gas meter: it does not
/// decode, or a check before the meter refused it. Go then reports the meter of
/// the block, and Rust reports 0.
pub const GAS_WITHOUT_METER: &str = "gas used without a gas meter";

/// The same, with a contract created or migrated later in the block. Go adds
/// that gas to the block's, which is part of the contract's stored position, so
/// records of the `wasm` store may differ too.
pub const GAS_WITHOUT_METER_THEN_CONTRACT: &str =
    "gas used without a gas meter, before a contract creation";

/// Go's IBC module writes the height into its localhost client at the start of
/// every block, and the node without IBC does not. Only that record counts, and
/// only this write. If [`crate::Options::intended`] has this name, the node must
/// leave the record as it was, and the app hash is compared without the write.
pub const IBC_LOCALHOST_CLIENT: &str = "ibc localhost client";

/// What Go's native x/epochs does at the start of a block in which an epoch
/// ends: its records and its `EventEpochEnd` and `EventEpochStart`. The node
/// calls the contract only. With this name in [`crate::Options::intended`], both
/// are left out as for [`IBC_LOCALHOST_CLIENT`]. It is an error to name this once
/// the state has an x/epochs contract, which must be equal like all else. What x/mint does at the end of a
/// day still differs, since it writes ordinary bank records.
pub const EPOCHS: &str = "native epochs";

/// The log of a transaction that ran out of gas. Go names the place in its code,
/// and Rust leaves it out. Everything else in the log is equal.
pub const OUT_OF_GAS_LOCATION: &str = "log without the out-of-gas location";

/// An error text in which Go names a line of its source, ` [path/file.go:12]`, and
/// Rust does not. The rest of the text is equal. In events, so are all others of
/// that phase.
pub const GO_SOURCE: &str = "text without the place in Go's source";

/// The log of a transaction that panics in Go. It holds a stack trace.
pub const GO_PANIC: &str = "log of a panic in Go";

/// Where in a block something happened. The order is that of execution.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub enum Phase {
    Genesis,
    Begin,
    Tx(usize),
    End,
    /// Somewhere in the block: only the application under test made this write.
    Unknown,
}

impl Phase {
    /// The phase with this number in a trace.
    pub(crate) fn of(number: u32, txs: usize) -> Self {
        match (number as usize).checked_sub(1) {
            None => Phase::Begin,
            Some(tx) if tx < txs => Phase::Tx(tx),
            Some(_) => Phase::End,
        }
    }
}

impl fmt::Display for Phase {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Phase::Genesis => write!(f, "genesis"),
            Phase::Begin => write!(f, "begin block"),
            Phase::Tx(i) => write!(f, "tx {i}"),
            Phase::End => write!(f, "end block"),
            Phase::Unknown => write!(f, "unknown phase"),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Difference {
    pub height: u64,
    /// For a record, the phase in which Go last wrote it.
    pub phase: Phase,
    /// What differs, such as `gas used`, `event` or `store bank`.
    pub what: String,
    /// Which one: an event's index or a record's key. May be empty.
    pub at: String,
    pub go: String,
    pub rust: String,
}

impl fmt::Display for Difference {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "height {}, {}: {}", self.height, self.phase, self.what)?;
        if !self.at.is_empty() {
            write!(f, " {}", self.at)?;
        }
        write!(f, "\n  go:   {}\n  rust: {}", self.go, self.rust)
    }
}

/// Collects the differences of one block.
pub(crate) struct Comparison {
    pub height: u64,
    pub found: Vec<Difference>,
}

impl Comparison {
    pub fn add(&mut self, phase: Phase, what: &str, at: String, go: String, rust: String) {
        let (height, what) = (self.height, what.to_string());
        self.found.push(Difference { height, phase, what, at, go, rust });
    }

    pub fn value<T: PartialEq + Debug>(&mut self, phase: Phase, what: &str, go: &T, rust: &T) {
        if go != rust {
            self.add(phase, what, String::new(), format!("{go:?}"), format!("{rust:?}"));
        }
    }

    pub fn bytes(
        &mut self,
        phase: Phase,
        what: &str,
        at: String,
        go: Option<&[u8]>,
        rust: Option<&[u8]>,
    ) {
        if go != rust {
            let first = match (go, rust) {
                (Some(a), Some(b)) => a.iter().zip(b).take_while(|(x, y)| x == y).count(),
                _ => 0,
            };
            self.add(phase, what, at, show(go, first), show(rust, first));
        }
    }

    /// Reports the first event that differs. Later ones usually differ only
    /// because they moved.
    fn events(&mut self, phase: Phase, go: &[&Event], rust: &[&Event]) {
        let same = go.iter().zip(rust).take_while(|(a, b)| a == b).count();
        if same == go.len() && same == rust.len() {
            return;
        }
        // Compared without the places, so that one cannot hide a later difference.
        let bare: Vec<Event> = go.iter().map(|e| without_source(e)).collect();
        let bare_same = bare.iter().zip(rust).take_while(|(a, b)| a == *b).count();
        let (what, same) = match bare_same == go.len() && bare_same == rust.len() {
            true => (GO_SOURCE, same),
            false => ("event", bare_same),
        };
        let show = |events: &[&Event]| {
            let event = events.get(same).map_or("absent".into(), |e| show_event(e));
            format!("{event} ({} events)", events.len())
        };
        self.add(phase, what, same.to_string(), show(go), show(rust));
    }

    /// Everything in a response except the app hash.
    pub fn responses(
        &mut self,
        txs: &[Bytes],
        go: &ResponseFinalizeBlock,
        rust: &ResponseFinalizeBlock,
    ) {
        for phase in [Phase::Begin, Phase::End] {
            let of = |r: &'_ ResponseFinalizeBlock| -> Vec<Event> {
                r.events.iter().filter(|e| event_phase(e) == phase).cloned().collect()
            };
            let (go, rust) = (of(go), of(rust));
            self.events(phase, &go.iter().collect::<Vec<_>>(), &rust.iter().collect::<Vec<_>>());
        }
        self.value(Phase::End, "tx result count", &go.tx_results.len(), &rust.tx_results.len());
        for (i, (a, b)) in go.tx_results.iter().zip(&rust.tx_results).enumerate() {
            let tx = Phase::Tx(i);
            self.value(tx, "code", &(&a.codespace, a.code), &(&b.codespace, b.code));
            let no_meter = b.gas_used == 0
                && (&a.codespace, a.code) == (&b.codespace, b.code)
                && failed_without_meter(&txs[i], a);
            let gas = match no_meter {
                false => "gas used",
                true if go.tx_results[i + 1..].iter().any(places_contract) => {
                    GAS_WITHOUT_METER_THEN_CONTRACT
                }
                true => GAS_WITHOUT_METER,
            };
            self.value(tx, gas, &a.gas_used, &b.gas_used);
            self.value(tx, "gas wanted", &a.gas_wanted, &b.gas_wanted);
            self.bytes(tx, "data", String::new(), Some(&a.data), Some(&b.data));
            self.events(
                tx,
                &a.events.iter().collect::<Vec<_>>(),
                &b.events.iter().collect::<Vec<_>>(),
            );
            let log = match without_location(&a.log) {
                Some(log) if log == b.log => OUT_OF_GAS_LOCATION,
                _ if a.log.starts_with("recovered: ") && a.log.contains("\nstack:\n") => GO_PANIC,
                _ if strip_source(&a.log) == b.log => GO_SOURCE,
                _ => "log",
            };
            self.value(tx, log, &a.log, &b.log);
            self.value(tx, "info", &a.info, &b.info);
        }
        let end = Phase::End;
        self.value(end, "validator updates", &go.validator_updates, &rust.validator_updates);
        self.value(
            end,
            "consensus param updates",
            &go.consensus_param_updates,
            &rust.consensus_param_updates,
        );
        self.value(
            end,
            "next block commit wait",
            &go.next_block_commit_wait,
            &rust.next_block_commit_wait,
        );
    }

    /// `writers` names the phase in which Go last wrote each changed record.
    pub fn records(&mut self, go: &Records, rust: &Records, writers: &HashMap<Vec<u8>, Phase>) {
        let mut one = |key: &[u8], a: Option<&Vec<u8>>, b: Option<&Vec<u8>>| {
            if a == b {
                return;
            }
            let (store, at) = match split_store_key(key) {
                Ok((store, key)) => (format!("store {store}"), format!("key 0x{}", hex::encode(key))),
                Err(_) => ("store".into(), format!("malformed key 0x{}", hex::encode(key))),
            };
            let phase = writers.get(key).copied().unwrap_or(Phase::Unknown);
            self.bytes(phase, &store, at, a.map(|v| &v[..]), b.map(|v| &v[..]));
        };
        for (key, value) in go {
            one(key, Some(value), rust.get(key));
        }
        for (key, value) in rust {
            if !go.contains_key(key) {
                one(key, None, Some(value));
            }
        }
    }
}

fn without_location(log: &str) -> Option<String> {
    let rest = log.strip_prefix("out of gas in location: ")?;
    Some(format!("out of gas{}", &rest[rest.find("; gasWanted: ")?..]))
}

fn without_source(event: &Event) -> Event {
    let mut event = event.clone();
    for attribute in &mut event.attributes {
        attribute.value = strip_source(&attribute.value);
    }
    event
}

/// Leaves out each ` [path/file.go:12]`.
fn strip_source(text: &str) -> String {
    let mut out = String::new();
    let mut rest = text;
    while let Some(start) = rest.find(" [") {
        let (before, from) = rest.split_at(start);
        out.push_str(before);
        let place = from.find(']').filter(|&end| {
            let line = from[2..end].rsplit_once(".go:");
            line.is_some_and(|(path, line)| {
                !path.contains([' ', '[']) && !line.is_empty() && line.bytes().all(|b| b.is_ascii_digit())
            })
        });
        let keep = if place.is_some() { 0 } else { 2 };
        out.push_str(&from[..keep]);
        rest = &from[place.map_or(2, |end| end + 1)..];
    }
    out + rest
}

/// Whether Go gave the transaction no meter. Its result then has neither a gas
/// limit nor events. A transaction that asks for no gas looks the same but had
/// a meter, so the transaction itself decides.
fn failed_without_meter(tx: &[u8], go: &ExecTxResult) -> bool {
    go.code != 0 && go.gas_wanted == 0 && go.events.is_empty() && gas_limit(tx) != Some(0)
}

/// The gas limit in a transaction's fee, or `None` if it does not decode.
fn gas_limit(tx: &[u8]) -> Option<u64> {
    #[derive(Message)]
    struct TxRaw {
        #[prost(bytes = "vec", tag = "2")]
        auth_info: Vec<u8>,
    }
    #[derive(Message)]
    struct AuthInfo {
        #[prost(message, optional, tag = "2")]
        fee: Option<Fee>,
    }
    #[derive(Message)]
    struct Fee {
        #[prost(uint64, tag = "2")]
        gas_limit: u64,
    }
    let auth_info = TxRaw::decode(tx).ok()?.auth_info;
    Some(AuthInfo::decode(&auth_info[..]).ok()?.fee?.gas_limit)
}

fn places_contract(result: &ExecTxResult) -> bool {
    let is = |e: &Event| e.r#type == "instantiate" || e.r#type == "migrate";
    result.code == 0 && result.events.iter().any(is)
}

/// Go marks block events with the phase that emitted them.
fn event_phase(event: &Event) -> Phase {
    match event.attributes.last() {
        Some(a) if a.key == "mode" && a.value == "BeginBlock" => Phase::Begin,
        _ => Phase::End,
    }
}

fn show_event(event: &Event) -> String {
    let attributes: Vec<String> = event
        .attributes
        .iter()
        .map(|a| format!("{}={:?}{}", a.key, a.value, if a.index { "" } else { " (not indexed)" }))
        .collect();
    format!("{}{{{}}}", event.r#type, attributes.join(", "))
}

/// Hex, cut to the bytes around the first difference if it is long.
fn show(value: Option<&[u8]>, first: usize) -> String {
    const WHOLE: usize = 256;
    match value {
        None => "absent".into(),
        Some(v) if v.len() <= WHOLE => format!("0x{}", hex::encode(v)),
        Some(v) => {
            let from = first.min(v.len()).saturating_sub(32);
            let to = (from + WHOLE).min(v.len());
            format!("{} bytes, from {from}: 0x{}", v.len(), hex::encode(&v[from..to]))
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use nibiru_node_abci::abci::EventAttribute;

    fn event(error: &str) -> Event {
        let value = error.to_string();
        let attribute = EventAttribute { key: "error".into(), value, index: true };
        Event { r#type: "x".into(), attributes: vec![attribute] }
    }

    fn found(go: &[Event], rust: &[Event]) -> Vec<(String, String)> {
        let mut c = Comparison { height: 1, found: vec![] };
        c.events(Phase::Begin, &go.iter().collect::<Vec<_>>(), &rust.iter().collect::<Vec<_>>());
        c.found.into_iter().map(|d| (d.what, d.at)).collect()
    }

    #[test]
    fn only_the_place_in_gos_source_is_left_out() {
        assert_eq!(strip_source("a [x/y-z/k.go:12]: b [c.go:3]"), "a: b");
        for same in ["a [x.go:]", "a [1 2.go:3]", "a [x.rs:3]", "a [b", "[x.go:3]", ""] {
            assert_eq!(strip_source(same), same);
        }
    }

    #[test]
    fn a_place_does_not_hide_a_later_event() {
        let (go, rust) = (event("no [k.go:1]"), event("no"));
        let named = |what: &str, at: &str| vec![(what.to_string(), at.to_string())];
        assert_eq!(found(&[go.clone(), event("a")], &[rust.clone(), event("a")]), named(GO_SOURCE, "0"));
        assert_eq!(found(&[go.clone(), event("a")], &[rust.clone(), event("b")]), named("event", "1"));
        assert_eq!(found(&[go.clone()], &[rust, event("b")]), named("event", "1"));
        assert_eq!(found(&[go], &[event("yes")]), named("event", "0"));
    }
}
