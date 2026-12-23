//! The structured `filter` argument of `tx_search`.

use nibiru_search_types::{Error, Event, Result, TxRecord};
use serde::Deserialize;

use crate::plan::{Heights, Predicate, Source};
use crate::value::Test;

/// Widest height range for a filter that names no attribute.
const MAX_HEIGHT_SCAN: i64 = 10_000;

/// Finds transactions by hash, height and groups of event attributes. Zero
/// height bounds are open.
#[derive(Clone, Debug, Default, PartialEq, Eq, Deserialize)]
#[serde(default)]
pub struct TxFilter {
    pub hash: String,
    pub min_height: i64,
    pub max_height: i64,
    pub events: Vec<EventGroup>,
}

/// One event of this type must satisfy every attribute condition.
#[derive(Clone, Debug, Default, PartialEq, Eq, Deserialize)]
#[serde(default)]
pub struct EventGroup {
    #[serde(rename = "type")]
    pub kind: String,
    pub attributes: Vec<AttributeFilter>,
}

/// Tests one attribute. Exactly one of `eq`, `json_string_eq` and `exists`
/// must be set.
#[derive(Clone, Debug, Default, PartialEq, Eq, Deserialize)]
#[serde(default)]
pub struct AttributeFilter {
    pub key: String,
    pub eq: Option<String>,
    pub json_string_eq: Option<String>,
    pub exists: bool,
}

impl AttributeFilter {
    fn test(&self) -> Result<Test> {
        if self.key.is_empty() {
            return Err(Error::Query("event attribute key is required".into()));
        }
        match (&self.eq, &self.json_string_eq, self.exists) {
            (Some(value), None, false) => Ok(Test::Equals(value.clone())),
            (None, Some(value), false) => Ok(Test::JsonEquals(value.clone())),
            (None, None, true) => Ok(Test::Exists),
            _ => Err(Error::Query(format!(
                "event attribute {:?} requires exactly one of eq, json_string_eq, or exists",
                self.key
            ))),
        }
    }
}

/// Checks each attribute filter, with the messages of the Go node.
pub fn validate_attributes(filters: &[AttributeFilter]) -> Result<()> {
    filters.iter().try_for_each(|f| f.test().map(drop))
}

/// Whether every condition matches some attribute of the event. Pass
/// `indexed_only` for transaction search, which ignores other attributes.
pub fn matches_attributes(
    event: &Event,
    filters: &[AttributeFilter],
    indexed_only: bool,
) -> bool {
    filters.iter().all(|filter| {
        let Ok(test) = filter.test() else {
            return false;
        };
        event.attributes.iter().any(|a| {
            a.key == filter.key
                && (a.index || !indexed_only)
                && test.accepts(&a.value, false)
        })
    })
}

impl TxFilter {
    /// Validates the filter and returns its height bounds and one list of
    /// index predicates per group that has attributes.
    pub(crate) fn plan(&self) -> Result<(Heights, Vec<Vec<Predicate>>)> {
        let (min, max) = (self.min_height, self.max_height);
        if min < 0 || max < 0 || (max > 0 && min > max) {
            return Err(Error::Query("invalid transaction height range".into()));
        }
        let mut groups = Vec::new();
        for (i, group) in self.events.iter().enumerate() {
            if group.kind.is_empty() {
                return Err(Error::Query(format!(
                    "event group {i} requires a type"
                )));
            }
            let mut predicates = Vec::new();
            for attribute in &group.attributes {
                let test = attribute.test().map_err(|e| match e {
                    Error::Query(message) => {
                        Error::Query(format!("event group {i}: {message}"))
                    }
                    other => other,
                })?;
                predicates.push(Predicate {
                    source: Source::Attribute {
                        kind: group.kind.clone(),
                        key: attribute.key.clone(),
                    },
                    test,
                });
            }
            for attribute in &group.attributes {
                let tag = format!("{}.{}", group.kind, attribute.key);
                if tag == "tx.hash" || tag == "tx.height" {
                    return Err(Error::Query(format!(
                        "event attribute {tag:?} is reserved"
                    )));
                }
            }
            if !predicates.is_empty() {
                groups.push(predicates);
            }
        }
        let wide = min == 0 || max == 0 || max - min >= MAX_HEIGHT_SCAN;
        if groups.is_empty() && self.hash.is_empty() && wide {
            return Err(Error::Query(format!(
                "structured transaction search without an indexed attribute or hash \
                 requires a height range of at most {MAX_HEIGHT_SCAN} blocks"
            )));
        }
        let upper = (max > 0).then_some(max.unsigned_abs());
        Ok((
            Heights {
                lower: min.unsigned_abs(),
                upper,
                exact: false,
            },
            groups,
        ))
    }

    pub(crate) fn decode_hash(&self) -> Result<Option<[u8; 32]>> {
        if self.hash.is_empty() {
            return Ok(None);
        }
        let text = self
            .hash
            .strip_prefix("0x")
            .or(self.hash.strip_prefix("0X"));
        let bytes = crate::plan::decode_hex(text.unwrap_or(&self.hash))
            .unwrap_or_default();
        bytes.try_into().map(Some).map_err(|_| {
            Error::Query(
                "transaction hash must be a 32-byte hexadecimal string".into(),
            )
        })
    }

    /// Whether index matches have to be checked on the receipt. The index does
    /// not list types alone, and it joins type and key: `a.b` with `c` looks
    /// like `a` with `b.c`. One dot leaves only one way to split them.
    pub(crate) fn needs_receipts(&self) -> bool {
        self.events.iter().any(|group| {
            let dots = |s: &str| s.matches('.').count();
            let mut keys = group.attributes.iter().map(|a| dots(&a.key));
            group.attributes.is_empty()
                || keys.any(|key| key + dots(&group.kind) > 0)
        })
    }

    pub(crate) fn matches_events(&self, tx: &TxRecord) -> bool {
        self.events.iter().all(|group| {
            tx.events.iter().any(|event| {
                event.kind == group.kind
                    && matches_attributes(event, &group.attributes, true)
            })
        })
    }
}
