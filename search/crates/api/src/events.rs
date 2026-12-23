//! `event_search`: single events in execution order, with a cursor.

use std::collections::HashSet;
use std::iter::Peekable;

use base64::prelude::{Engine as _, BASE64_URL_SAFE_NO_PAD};
use nibiru_search_query::{
    matches_attributes, validate_attributes, AttributeFilter, PositionIter,
};
use nibiru_search_store::{Engine, EventKey, Store};
use nibiru_search_types::{Error, Event, Position, Result, SearchStore};
use serde::ser::SerializeMap;
use serde::{Serialize, Serializer};
use sha2::{Digest, Sha256};

use crate::json;

const DEFAULT_LIMIT: i64 = 50;
const MAX_LIMIT: i64 = 200;

/// Phases in execution order. The index is the phase number in a cursor.
const PHASES: [&str; 3] = ["begin_block", "tx", "end_block"];
const BEGIN: u8 = 0;
const TX: u8 = 1;
const END: u8 = 2;

/// Selects single events. Every attribute condition must match the same event.
/// Zero height bounds are open. The serialized form is part of a cursor.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize)]
pub struct EventFilter {
    #[serde(skip_serializing_if = "is_zero")]
    pub min_height: i64,
    #[serde(skip_serializing_if = "is_zero")]
    pub max_height: i64,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub phases: Vec<String>,
    #[serde(rename = "type", skip_serializing_if = "String::is_empty")]
    pub kind: String,
    #[serde(
        skip_serializing_if = "Vec::is_empty",
        serialize_with = "attributes"
    )]
    pub attributes: Vec<AttributeFilter>,
}

fn is_zero(n: &i64) -> bool {
    *n == 0
}

/// Also used to measure the structured filter of `tx_search`.
pub(crate) fn attributes<S: Serializer>(
    filters: &[AttributeFilter],
    out: S,
) -> std::result::Result<S::Ok, S::Error> {
    #[derive(Serialize)]
    struct Attribute<'a> {
        key: &'a str,
        #[serde(skip_serializing_if = "Option::is_none")]
        eq: &'a Option<String>,
        #[serde(skip_serializing_if = "Option::is_none")]
        json_string_eq: &'a Option<String>,
        #[serde(skip_serializing_if = "std::ops::Not::not")]
        exists: bool,
    }
    out.collect_seq(filters.iter().map(|f| Attribute {
        key: &f.key,
        eq: &f.eq,
        json_string_eq: &f.json_string_eq,
        exists: f.exists,
    }))
}

impl EventFilter {
    fn validate(&self) -> Result<()> {
        let (min, max) = (self.min_height, self.max_height);
        if min < 0 || max < 0 || (max > 0 && min > max) {
            return Err(Error::Query("invalid event height range".into()));
        }
        if let Some(phase) =
            self.phases.iter().find(|p| !PHASES.contains(&p.as_str()))
        {
            return Err(Error::Query(format!("unknown event phase {phase:?}")));
        }
        validate_attributes(&self.attributes)
    }

    fn wants(&self, phase: u8) -> bool {
        self.phases.is_empty()
            || self.phases.iter().any(|p| p == PHASES[usize::from(phase)])
    }

    fn matches(&self, event: &Event) -> bool {
        (self.kind.is_empty() || self.kind == event.kind)
            && matches_attributes(event, &self.attributes, false)
    }

    /// The index to read. Without one, every event is a candidate.
    fn index(&self) -> Option<EventKey<'_>> {
        let value = self.attributes.iter().find_map(|f| {
            match (&f.eq, &f.json_string_eq) {
                (Some(value), _) => Some(EventKey::Value { key: &f.key, value }),
                (_, Some(value)) => Some(EventKey::Json { key: &f.key, value }),
                _ => None,
            }
        });
        value
            .or_else(|| {
                (!self.kind.is_empty()).then_some(EventKey::Kind(&self.kind))
            })
            .or_else(|| self.attributes.first().map(|f| EventKey::Key(&f.key)))
    }
}

#[derive(Debug, Serialize)]
pub struct EventPage {
    pub events: Vec<Found>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub next_cursor: String,
    pub coverage: Vec<HeightRange>,
}

/// An inclusive range of indexed heights. Results write heights as strings.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct HeightRange(pub u64, pub u64);

impl Serialize for HeightRange {
    fn serialize<S: Serializer>(
        &self,
        out: S,
    ) -> std::result::Result<S::Ok, S::Error> {
        let mut map = out.serialize_map(Some(2))?;
        map.serialize_entry("min_height", &self.0.to_string())?;
        map.serialize_entry("max_height", &self.1.to_string())?;
        map.end()
    }
}

/// Where an event was emitted. The order is execution order, which differs
/// from `Position`: the end block events come after the transactions.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
struct Place {
    height: u64,
    phase: u8,
    tx: u32,
    /// Counted within the phase, or within the transaction.
    event: u32,
}

#[derive(Debug)]
pub struct Found {
    place: Place,
    tx_hash: Option<[u8; 32]>,
    event: Event,
}

impl Serialize for Found {
    fn serialize<S: Serializer>(
        &self,
        out: S,
    ) -> std::result::Result<S::Ok, S::Error> {
        let mut map = out.serialize_map(None)?;
        map.serialize_entry("height", &self.place.height.to_string())?;
        map.serialize_entry("phase", PHASES[usize::from(self.place.phase)])?;
        if let Some(hash) = &self.tx_hash {
            map.serialize_entry("tx_index", &self.place.tx)?;
            map.serialize_entry("tx_hash", &json::hash(hash))?;
        }
        map.serialize_entry("event_index", &self.place.event)?;
        map.serialize_entry("event", &ByKind(&self.event))?;
        map.end()
    }
}

/// `{type: {key: value}}` with the first value of each key.
struct ByKind<'a>(&'a Event);
struct FirstValues<'a>(&'a Event);

impl Serialize for ByKind<'_> {
    fn serialize<S: Serializer>(
        &self,
        out: S,
    ) -> std::result::Result<S::Ok, S::Error> {
        out.collect_map([(&self.0.kind, FirstValues(self.0))])
    }
}

impl Serialize for FirstValues<'_> {
    fn serialize<S: Serializer>(
        &self,
        out: S,
    ) -> std::result::Result<S::Ok, S::Error> {
        let mut seen = HashSet::new();
        let first = self.0.attributes.iter().filter(|a| seen.insert(&a.key));
        out.collect_map(first.map(|a| (&a.key, &a.value)))
    }
}

/// Returns up to `limit` events in execution order. The cursor fixes the upper
/// height and the indexed ranges, so all pages come from the same set.
pub fn event_search<E: Engine>(
    store: &Store<E>,
    filter: &EventFilter,
    cursor: &str,
    limit: i64,
    check: &dyn Fn() -> Result<()>,
) -> Result<EventPage> {
    filter.validate()?;
    let limit = if limit == 0 { DEFAULT_LIMIT } else { limit };
    if !(1..=MAX_LIMIT).contains(&limit) {
        let message =
            format!("event search limit must be between 1 and {MAX_LIMIT}");
        return Err(Error::Query(message));
    }
    check()?;

    let covered = store.coverage()?;
    let mut page = EventPage {
        events: vec![],
        next_cursor: String::new(),
        coverage: vec![],
    };
    if covered.is_empty() && cursor.is_empty() {
        return Ok(page);
    }
    let mut head = covered.last().map_or(0, |range| range.1);
    if filter.max_height > 0 {
        head = head.min(filter.max_height.unsigned_abs());
    }
    let filter_digest: [u8; 32] = Sha256::digest(json::encode(filter)).into();
    let cursor = match cursor {
        "" => None,
        text => Some(Cursor::decode(text)?),
    };
    if let Some(cursor) = &cursor {
        if cursor.filter != filter_digest || cursor.head > head {
            return Err(Error::Query(
                "event search cursor does not match the query".into(),
            ));
        }
        head = cursor.head;
    }
    let lowest = filter.min_height.max(1).unsigned_abs();
    page.coverage = covered
        .iter()
        .map(|range| HeightRange(range.0.max(lowest), range.1.min(head)))
        .filter(|range| range.0 <= range.1)
        .collect();
    let coverage_digest = digest_coverage(&page.coverage);
    let mut after = None;
    if let Some(cursor) = &cursor {
        if cursor.coverage != coverage_digest {
            let message = "event index coverage changed; start a new search";
            return Err(Error::Query(message.into()));
        }
        after = Some(cursor.after);
    }
    let Some(first) = page.coverage.first().map(|range| range.0) else {
        return Ok(page);
    };
    if after.is_some_and(|at| at.height < first || at.height > head) {
        return Err(Error::Query("invalid event search cursor position".into()));
    }

    for range in page.coverage.clone() {
        let from = range.0.max(after.map_or(0, |at| at.height));
        if from > range.1 {
            continue;
        }
        let mut blocks = Candidates::new(store, filter, (from, range.1))?;
        while let Some(found) = blocks.next(check)? {
            for event in found {
                if after.is_some_and(|at| event.place <= at)
                    || !filter.matches(&event.event)
                {
                    continue;
                }
                if page.events.len() as i64 == limit {
                    let after = page.events[page.events.len() - 1].place;
                    let (filter, coverage) = (filter_digest, coverage_digest);
                    page.next_cursor = Cursor {
                        head,
                        after,
                        filter,
                        coverage,
                    }
                    .encode();
                    return Ok(page);
                }
                page.events.push(event);
            }
        }
    }
    Ok(page)
}

/// Loads candidate events one block at a time.
struct Candidates<'a, E> {
    store: &'a Store<E>,
    filter: &'a EventFilter,
    /// `None` reads every height.
    index: Option<Peekable<PositionIter<'a>>>,
    next: u64,
    last: u64,
}

impl<'a, E: Engine> Candidates<'a, E> {
    fn new(
        store: &'a Store<E>,
        filter: &'a EventFilter,
        heights: (u64, u64),
    ) -> Result<Self> {
        let index = match filter.index() {
            Some(by) => Some(store.events(by, heights, false)?.peekable()),
            None => None,
        };
        Ok(Candidates {
            store,
            filter,
            index,
            next: heights.0,
            last: heights.1,
        })
    }

    /// The candidates of the next block in execution order.
    fn next(
        &mut self,
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Option<Vec<Found>>> {
        let Some(index) = &mut self.index else {
            if self.next > self.last {
                return Ok(None);
            }
            check()?;
            self.next += 1;
            return self.all(self.next - 1).map(Some);
        };
        let Some(first) = index.next().transpose()? else {
            return Ok(None);
        };
        let height = first.height;
        let mut positions = vec![first];
        while let Some(p) =
            index.next_if(|p| p.as_ref().map_or(true, |p| p.height == height))
        {
            positions.push(p?);
        }
        check()?;
        self.at(height, &positions, check).map(Some)
    }

    fn all(&self, height: u64) -> Result<Vec<Found>> {
        // Block events alone do not need the receipts.
        if !self.filter.wants(TX) {
            return self.block_events(height, None);
        }
        let block = self.store.block(height)?.ok_or_else(|| missing(height))?;
        let mut found = split(height, block.block_events, None);
        for tx in block.txs {
            found.extend(tx.events.into_iter().enumerate().map(|(i, event)| {
                Found {
                    place: Place {
                        height,
                        phase: TX,
                        tx: tx.index,
                        event: i as u32,
                    },
                    tx_hash: Some(tx.hash),
                    event,
                }
            }));
        }
        self.finish(found)
    }

    fn at(
        &self,
        height: u64,
        positions: &[Position],
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Vec<Found>> {
        // Block events come first in chain order.
        let (block, txs) =
            positions.split_at(positions.partition_point(|p| p.tx.is_none()));
        let mut found = Vec::new();
        if !block.is_empty()
            && (self.filter.wants(BEGIN) || self.filter.wants(END))
        {
            found = self.block_events(height, Some(block))?;
        }
        if self.filter.wants(TX) {
            for group in txs.chunk_by(|a, b| a.tx == b.tx) {
                check()?;
                let index = group[0].tx.unwrap_or_default();
                let tx = self
                    .store
                    .tx(height, index)?
                    .ok_or_else(|| missing(height))?;
                for event in group.iter().filter_map(|p| p.event) {
                    let content = tx.events.get(event as usize).cloned();
                    found.push(Found {
                        place: Place {
                            height,
                            phase: TX,
                            tx: index,
                            event,
                        },
                        tx_hash: Some(tx.hash),
                        event: content.ok_or_else(|| missing(height))?,
                    });
                }
            }
        }
        self.finish(found)
    }

    fn block_events(
        &self,
        height: u64,
        only: Option<&[Position]>,
    ) -> Result<Vec<Found>> {
        let head = self
            .store
            .block_head(height)?
            .ok_or_else(|| missing(height))?;
        self.finish(split(height, head.block_events, only))
    }

    fn finish(&self, mut found: Vec<Found>) -> Result<Vec<Found>> {
        found.retain(|f| self.filter.wants(f.place.phase));
        found.sort_by_key(|f| f.place);
        Ok(found)
    }
}

fn missing(height: u64) -> Error {
    Error::Storage(format!("indexed height {height} is incomplete"))
}

/// Splits block events into phases by their final `mode` attribute, which is
/// removed. Events without one belong after the transactions. `only` keeps the
/// events at these positions.
fn split(
    height: u64,
    events: Vec<Event>,
    only: Option<&[Position]>,
) -> Vec<Found> {
    let wanted: Option<HashSet<u32>> =
        only.map(|list| list.iter().filter_map(|p| p.event).collect());
    let mut counts = [0; PHASES.len()];
    let mut found = Vec::new();
    for (i, mut event) in events.into_iter().enumerate() {
        let mode = event
            .attributes
            .last()
            .filter(|a| a.key == "mode")
            .map(|a| a.value.as_str());
        let (phase, strip) = match mode {
            Some("BeginBlock") => (BEGIN, true),
            Some("EndBlock") => (END, true),
            _ => (END, false),
        };
        if strip {
            event.attributes.pop();
        }
        let count = &mut counts[usize::from(phase)];
        if wanted.as_ref().is_none_or(|w| w.contains(&(i as u32))) {
            let place = Place {
                height,
                phase,
                tx: 0,
                event: *count,
            };
            found.push(Found {
                place,
                tx_hash: None,
                event,
            });
        }
        *count += 1;
    }
    found
}

/// The digest covers the ranges with heights as JSON numbers.
fn digest_coverage(ranges: &[HeightRange]) -> [u8; 32] {
    let list: Vec<_> = ranges
        .iter()
        .map(|r| format!("{{\"min_height\":{},\"max_height\":{}}}", r.0, r.1))
        .collect();
    Sha256::digest(format!("[{}]", list.join(","))).into()
}

/// The same bytes as the Go node's cursor, so either server continues a search
/// that the other one started.
struct Cursor {
    head: u64,
    after: Place,
    filter: [u8; 32],
    coverage: [u8; 32],
}

const CURSOR_VERSION: u8 = 1;
const CURSOR_SIZE: usize = 1 + 8 + (8 + 1 + 4 + 4) + 32 + 32;

impl Cursor {
    fn encode(&self) -> String {
        let mut out = vec![CURSOR_VERSION];
        out.extend(self.head.to_be_bytes());
        out.extend(self.after.height.to_be_bytes());
        out.push(self.after.phase);
        out.extend(self.after.tx.to_be_bytes());
        out.extend(self.after.event.to_be_bytes());
        out.extend(self.filter);
        out.extend(self.coverage);
        BASE64_URL_SAFE_NO_PAD.encode(out)
    }

    fn decode(text: &str) -> Result<Self> {
        let bad = || Error::Query("invalid event search cursor".into());
        let data = BASE64_URL_SAFE_NO_PAD.decode(text).map_err(|_| bad())?;
        let data: [u8; CURSOR_SIZE] = data.try_into().map_err(|_| bad())?;
        let int =
            |at: usize| u64::from_be_bytes(data[at..at + 8].try_into().unwrap());
        let short =
            |at: usize| u32::from_be_bytes(data[at..at + 4].try_into().unwrap());
        let cursor = Cursor {
            head: int(1),
            after: Place {
                height: int(9),
                phase: data[17],
                tx: short(18),
                event: short(22),
            },
            filter: data[26..58].try_into().unwrap(),
            coverage: data[58..].try_into().unwrap(),
        };
        if data[0] != CURSOR_VERSION
            || cursor.head == 0
            || i64::try_from(cursor.head).is_err()
        {
            return Err(bad());
        }
        Ok(cursor)
    }
}

#[cfg(test)]
#[path = "events_test.rs"]
mod tests;
