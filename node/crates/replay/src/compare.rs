use std::collections::HashMap;
use std::fmt::{self, Debug};

use nibiru_node_abci::abci::{Event, ResponseFinalizeBlock};
use nibiru_node_store::split_store_key;

use crate::trace::Records;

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
        let show = |events: &[&Event]| {
            let event = events.get(same).map_or("absent".into(), |e| show_event(e));
            format!("{event} ({} events)", events.len())
        };
        self.add(phase, "event", same.to_string(), show(go), show(rust));
    }

    /// Everything in a response except the app hash.
    pub fn responses(&mut self, go: &ResponseFinalizeBlock, rust: &ResponseFinalizeBlock) {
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
            self.value(tx, "gas used", &a.gas_used, &b.gas_used);
            self.value(tx, "gas wanted", &a.gas_wanted, &b.gas_wanted);
            self.bytes(tx, "data", String::new(), Some(&a.data), Some(&b.data));
            self.events(
                tx,
                &a.events.iter().collect::<Vec<_>>(),
                &b.events.iter().collect::<Vec<_>>(),
            );
            self.value(tx, "log", &a.log, &b.log);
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
