//! Structured subscriptions: the `filter` argument, and `slim` queries. They
//! deliver only the events that match, as in `bft/state/eventsearch`.

use std::collections::BTreeMap;

use nibiru_bft_types::proto::abci;
use nibiru_bft_types::Time;
use serde::ser::SerializeMap;
use serde::{Deserialize, Serialize, Serializer};
use serde_json::Value;

use crate::json::go;
use crate::jsonrpc::encode;
use crate::query::{Condition, Query, Test};

const MAX_BYTES: usize = 16 * 1024;
const MAX_ENTRIES: usize = 16;
const MAX_ATTRIBUTES: usize = 16;

pub const BEGIN_BLOCK: &str = "begin_block";
pub const TX: &str = "tx";
pub const END_BLOCK: &str = "end_block";

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct LiveFilter {
    /// Send every block, also without a matching event.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    blocks: bool,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    any: Vec<Entry>,
}

/// Matches one event.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
struct Entry {
    #[serde(skip_serializing)]
    min_height: Option<Value>,
    #[serde(skip_serializing)]
    max_height: Option<Value>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    phases: Vec<String>,
    #[serde(rename = "type")]
    kind: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    attributes: Vec<Attribute>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
struct Attribute {
    key: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    eq: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    json_string_eq: Option<String>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    exists: bool,
}

impl LiveFilter {
    pub fn parse(json: &str) -> Result<Self, String> {
        if json.len() > MAX_BYTES {
            return Err("maximum live filter length exceeded (16 KiB)".into());
        }
        let filter: Self = serde_json::from_str(json)
            .map_err(|e| format!("invalid live filter: {e}"))?;
        filter.validate()?;
        Ok(filter)
    }

    fn validate(&self) -> Result<(), String> {
        if !self.blocks && self.any.is_empty() {
            return Err(
                "filter requires blocks or at least one any entry".into()
            );
        }
        if self.any.len() > MAX_ENTRIES {
            return Err(format!(
                "filter any allows at most {MAX_ENTRIES} entries"
            ));
        }
        for (i, entry) in self.any.iter().enumerate() {
            let why = if entry.min_height.is_some() || entry.max_height.is_some()
            {
                ": height bounds are not supported".into()
            } else if entry.kind.is_empty() {
                ": event type is required".into()
            } else if entry.attributes.len() > MAX_ATTRIBUTES {
                format!(" allows at most {MAX_ATTRIBUTES} attributes")
            } else {
                match entry.check() {
                    Ok(()) => continue,
                    Err(why) => format!(": {why}"),
                }
            };
            return Err(format!("filter any[{i}]{why}"));
        }
        Ok(())
    }

    /// Reads a query that asks for one attribute of one kind of message in
    /// each branch.
    pub fn from_query(query: &Query) -> Result<Self, String> {
        let branches = branches(query)?.into_iter().map(entry);
        let filter = Self {
            blocks: false,
            any: branches.collect::<Result<_, _>>()?,
        };
        filter.validate()?;
        Ok(filter)
    }

    /// Identifies the subscription.
    pub fn key(&self) -> String {
        format!("filter:{}", encode(self))
    }

    /// What a block sends, before its transactions.
    pub fn block_frame(
        &self,
        height: i64,
        time: Time,
        events: &[abci::Event],
    ) -> Option<String> {
        let (begin, end) = split_phases(events);
        let mut found = self.select(BEGIN_BLOCK, &begin, None);
        found.extend(self.select(END_BLOCK, &end, None));
        (self.blocks || !found.is_empty()).then(|| {
            encode(&Frame {
                height,
                time: Some(time),
                tx_hash: None,
                events: found,
            })
        })
    }

    pub fn tx_frame(
        &self,
        height: i64,
        index: u32,
        hash: &str,
        events: &[abci::Event],
    ) -> Option<String> {
        let events: Vec<_> = events.iter().map(whole).collect();
        let found = self.select(TX, &events, Some(index));
        (!found.is_empty()).then(|| {
            encode(&Frame {
                height,
                time: None,
                tx_hash: Some(hash),
                events: found,
            })
        })
    }

    fn select<'a>(
        &self,
        phase: &'static str,
        events: &[(&'a str, &'a [abci::EventAttribute])],
        tx_index: Option<u32>,
    ) -> Vec<Row<'a>> {
        let matching = events.iter().enumerate().filter(|(_, (kind, attrs))| {
            self.any.iter().any(|e| e.matches(phase, kind, attrs))
        });
        matching
            .map(|(i, (kind, attributes))| Row {
                phase,
                tx_index,
                event_index: i as u32,
                event: BTreeMap::from([(*kind, Ordered(attributes))]),
            })
            .collect()
    }
}

impl Entry {
    fn check(&self) -> Result<(), String> {
        for phase in &self.phases {
            if ![BEGIN_BLOCK, TX, END_BLOCK].contains(&phase.as_str()) {
                return Err(format!("unknown event phase {phase:?}"));
            }
        }
        for a in &self.attributes {
            if a.key.is_empty() {
                return Err("event attribute key is required".into());
            }
            let set = [a.eq.is_some(), a.json_string_eq.is_some(), a.exists];
            if set.iter().filter(|set| **set).count() != 1 {
                return Err(format!(
                    "event attribute {:?} requires exactly one of eq, \
                     json_string_eq, or exists",
                    a.key
                ));
            }
        }
        Ok(())
    }

    fn matches(
        &self,
        phase: &str,
        kind: &str,
        attributes: &[abci::EventAttribute],
    ) -> bool {
        self.kind == kind
            && (self.phases.is_empty() || self.phases.iter().any(|p| p == phase))
            && self
                .attributes
                .iter()
                .all(|wanted| attributes.iter().any(|a| wanted.matches(a)))
    }
}

impl Attribute {
    fn matches(&self, attribute: &abci::EventAttribute) -> bool {
        self.key == attribute.key
            && match (&self.eq, &self.json_string_eq) {
                (Some(text), _) => attribute.value == *text,
                (_, Some(text)) => {
                    serde_json::from_str::<String>(&attribute.value)
                        .is_ok_and(|value| value == *text)
                }
                _ => self.exists,
            }
    }
}

type EventRef<'a> = (&'a str, &'a [abci::EventAttribute]);

fn whole(event: &abci::Event) -> EventRef<'_> {
    (&event.r#type, &event.attributes)
}

/// The SDK marks the phase of a block event with a last attribute `mode`.
fn split_phases(
    events: &[abci::Event],
) -> (Vec<EventRef<'_>>, Vec<EventRef<'_>>) {
    let (mut begin, mut end) = (Vec::new(), Vec::new());
    for event in events {
        let (kind, attributes) = whole(event);
        match attributes.split_last() {
            Some((mode, rest)) if mode.key == "mode" => {
                match mode.value.as_str() {
                    "BeginBlock" => begin.push((kind, rest)),
                    "EndBlock" => end.push((kind, rest)),
                    _ => end.push((kind, attributes)),
                }
            }
            _ => end.push((kind, attributes)),
        }
    }
    (begin, end)
}

#[derive(Serialize)]
struct Frame<'a> {
    #[serde(with = "go")]
    height: i64,
    #[serde(serialize_with = "time", skip_serializing_if = "Option::is_none")]
    time: Option<Time>,
    #[serde(skip_serializing_if = "Option::is_none")]
    tx_hash: Option<&'a str>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    events: Vec<Row<'a>>,
}

fn time<S: Serializer>(time: &Option<Time>, s: S) -> Result<S::Ok, S::Error> {
    go::serialize(time, s)
}

#[derive(Serialize)]
struct Row<'a> {
    phase: &'static str,
    #[serde(skip_serializing_if = "Option::is_none")]
    tx_index: Option<u32>,
    event_index: u32,
    event: BTreeMap<&'a str, Ordered<'a>>,
}

/// Attributes as an object in their order. The first value of a key counts.
struct Ordered<'a>(&'a [abci::EventAttribute]);

impl Serialize for Ordered<'_> {
    fn serialize<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        let mut seen = std::collections::HashSet::new();
        let mut map = s.serialize_map(None)?;
        for attribute in self.0 {
            if seen.insert(&attribute.key) {
                map.serialize_entry(&attribute.key, &attribute.value)?;
            }
        }
        map.end()
    }
}

/// The conjunctions whose `OR` is the query.
fn branches(query: &Query) -> Result<Vec<Vec<Condition>>, String> {
    let limited = |count: usize| match count > MAX_ENTRIES {
        true => Err(format!("slim query allows at most {MAX_ENTRIES} branches")),
        false => Ok(()),
    };
    match query {
        Query::All(conditions) => Ok(vec![conditions.clone()]),
        Query::Or(terms) => {
            let mut all = Vec::new();
            for term in terms {
                let next = branches(term)?;
                limited(all.len() + next.len())?;
                all.extend(next);
            }
            Ok(all)
        }
        Query::And(terms) => {
            let mut all = vec![Vec::new()];
            for term in terms {
                let next = branches(term)?;
                limited(all.len() * next.len())?;
                all = all
                    .iter()
                    .flat_map(|left| {
                        next.iter().map(move |right| {
                            [left.as_slice(), right.as_slice()].concat()
                        })
                    })
                    .collect();
            }
            Ok(all)
        }
    }
}

fn entry(branch: Vec<Condition>) -> Result<Entry, String> {
    let mut entry = Entry::default();
    let mut message: Option<&str> = None;
    for c in &branch {
        let equal = match &c.test {
            Test::Equals(text) => Some(text.as_str()),
            _ => None,
        };
        let refuse = |why: &str| Err(format!("slim query condition {c} {why}"));
        match c.tag.as_str() {
            "tm.event" => {
                let Some(kind) = equal else {
                    return refuse(
                        "requires equality to 'Tx' or 'NewBlockEvents'",
                    );
                };
                if let Some(other) = message.filter(|m| *m != kind) {
                    return refuse(&format!(
                        "conflicts with tm.event = '{other}'"
                    ));
                }
                message = Some(kind);
                entry.phases = match kind {
                    "Tx" => vec![TX.into()],
                    "NewBlockEvents" => {
                        vec![BEGIN_BLOCK.into(), END_BLOCK.into()]
                    }
                    _ => {
                        return Err(format!(
                            "slim query does not support condition {c}"
                        ))
                    }
                };
                continue;
            }
            "tx.height" | "block.height" | "tx.hash" => {
                return Err(format!(
                    "slim query does not support condition {c}"
                ));
            }
            _ => {}
        }
        let (kind, key) = match c.tag.split_once('.') {
            Some((kind, key)) if !kind.is_empty() && !key.is_empty() => {
                (kind, key)
            }
            _ => return refuse("requires an event type and attribute"),
        };
        if key.contains('.') {
            return refuse("has an ambiguous tag; use exactly one dot");
        }
        if key == "mode" {
            return refuse("can match a block phase marker");
        }
        let Some(value) = equal.filter(|value| !value.is_empty()) else {
            return refuse("requires equality to a nonempty quoted string");
        };
        if !entry.kind.is_empty() {
            return refuse(
                "adds a second attribute predicate; regular subscriptions can \
                 match those predicates across events",
            );
        }
        entry.kind = kind.into();
        entry.attributes = vec![Attribute {
            key: key.into(),
            eq: Some(value.into()),
            ..Default::default()
        }];
    }
    let missing = if entry.kind.is_empty() {
        "an event attribute"
    } else if message.is_none() {
        "tm.event = 'Tx' or 'NewBlockEvents'"
    } else {
        return Ok(entry);
    };
    let branch = Query::All(branch).to_string();
    Err(format!("slim query branch {branch:?} requires {missing}"))
}
