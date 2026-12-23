//! Turns parsed conditions into height bounds, a hash and index predicates.

use nibiru_search_types::{Error, Result};

use crate::syntax::{Arg, Condition, Op};
use crate::value::{Bounds, Test};

const TX_HASH: &str = "tx.hash";
const TX_HEIGHT: &str = "tx.height";
const BLOCK_HEIGHT: &str = "block.height";

/// What a predicate reads.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum Source {
    Attribute {
        kind: String,
        key: String,
    },
    /// Every transaction, with its height as the value.
    TxHeight,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct Predicate {
    pub source: Source,
    pub test: Test,
}

impl Predicate {
    /// No index lists the matches, so their values have to be read.
    pub fn is_scan(&self) -> bool {
        matches!(self.source, Source::Attribute { .. })
            && !matches!(self.test, Test::Equals(_))
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct Heights {
    pub lower: u64,
    /// `None` means up to the last indexed height.
    pub upper: Option<u64>,
    /// The query named one height with `=`.
    pub exact: bool,
}

#[derive(Debug, Default, PartialEq, Eq)]
pub(crate) struct Plan {
    pub heights: Heights,
    pub hash: Option<Vec<u8>>,
    /// The conditions contradict each other or name nothing that is indexed.
    pub empty: bool,
    /// All must match. Empty when only heights or a hash were given.
    pub predicates: Vec<Predicate>,
}

pub(crate) fn plan_tx(conditions: Vec<Condition>) -> Result<Plan> {
    let mut plan = Plan::default();
    let mut rest = Vec::new();
    for c in conditions {
        if c.tag != TX_HASH {
            rest.push(c);
            continue;
        }
        let (Op::Eq, Arg::String(text)) = (c.op, &c.arg) else {
            return Err(hash_error(
                "tx.hash requires equality with a quoted hexadecimal hash",
            ));
        };
        let hash = decode_hex(text).map_err(hash_error)?;
        plan.empty |= plan.hash.as_ref().is_some_and(|other| *other != hash);
        plan.hash = Some(hash);
    }
    plan.finish(rest, TX_HEIGHT)
}

pub(crate) fn plan_block(conditions: Vec<Condition>) -> Result<Plan> {
    Plan::default().finish(conditions, BLOCK_HEIGHT)
}

impl Plan {
    fn finish(
        mut self,
        conditions: Vec<Condition>,
        height_key: &str,
    ) -> Result<Plan> {
        let mut rest = Vec::new();
        for c in conditions {
            if c.tag == height_key && !matches!(c.op, Op::Exists | Op::Contains)
            {
                self.bound_height(&c)?;
            } else {
                rest.push(c);
            }
        }
        self.empty |= self
            .heights
            .upper
            .is_some_and(|upper| self.heights.lower > upper);

        // Bounds on one attribute join into a single test on each value.
        let mut tests: Vec<(String, Test)> = Vec::new();
        for Condition { tag, op, arg } in rest {
            if tag == BLOCK_HEIGHT && height_key == BLOCK_HEIGHT {
                let message =
                    format!("{BLOCK_HEIGHT} requires an integer comparison");
                return Err(Error::Query(message));
            }
            let bounds = match (op, arg) {
                (Op::Exists, _) | (_, Arg::None) => {
                    tests.push((tag, Test::Exists));
                    continue;
                }
                (Op::Contains, Arg::String(s)) => {
                    tests.push((tag, Test::Contains(s)));
                    continue;
                }
                (_, Arg::String(s)) => {
                    tests.push((tag, Test::Equals(s)));
                    continue;
                }
                (Op::Eq, Arg::Number(n)) if !n.contains('.') => {
                    tests
                        .push((tag, Test::Equals(canonical_integer(&n).into())));
                    continue;
                }
                (op, Arg::Number(n)) => Bounds::Number {
                    fractions: n.contains('.'),
                    bounds: vec![(op, n)],
                },
                (op, Arg::Time(t)) => Bounds::Time(vec![(op, t)]),
            };
            let same_tag = tests.iter_mut().find_map(|(t, test)| match test {
                Test::Range(existing) if *t == tag => Some(existing),
                _ => None,
            });
            match (same_tag, bounds) {
                (None, bounds) => tests.push((tag, Test::Range(bounds))),
                (
                    Some(Bounds::Number { fractions, bounds }),
                    Bounds::Number {
                        fractions: more_fractions,
                        bounds: more,
                    },
                ) => {
                    *fractions |= more_fractions;
                    bounds.extend(more);
                }
                (Some(Bounds::Time(bounds)), Bounds::Time(more)) => {
                    bounds.extend(more)
                }
                _ => {
                    return Err(Error::Query(format!(
                        "{tag} cannot combine numeric and temporal comparisons"
                    )))
                }
            }
        }

        for (tag, test) in tests {
            let source = if tag == TX_HEIGHT && height_key == TX_HEIGHT {
                Source::TxHeight
            } else if let Some((kind, key)) = tag.split_once('.') {
                Source::Attribute {
                    kind: kind.into(),
                    key: key.into(),
                }
            } else {
                // Indexed attributes always have a dot between kind and key.
                self.empty = true;
                continue;
            };
            self.predicates.push(Predicate { source, test });
        }
        Ok(self)
    }

    fn bound_height(&mut self, c: &Condition) -> Result<()> {
        let height = match &c.arg {
            // Saturating is exact enough: no block has the largest height.
            Arg::Number(n) if !n.contains('.') => {
                canonical_integer(n).parse::<u64>().unwrap_or(u64::MAX)
            }
            _ => {
                return Err(Error::Query(format!(
                    "{} requires an integer operand",
                    c.tag
                )))
            }
        };
        let Heights {
            lower,
            upper,
            exact,
        } = &mut self.heights;
        *exact |= c.op == Op::Eq;
        if matches!(c.op, Op::Eq | Op::Gt | Op::Ge) {
            *lower =
                (*lower).max(height.saturating_add(u64::from(c.op == Op::Gt)));
        }
        if matches!(c.op, Op::Eq | Op::Lt | Op::Le) {
            let height = match c.op {
                Op::Lt => height.checked_sub(1),
                _ => Some(height),
            };
            self.empty |= height.is_none();
            let height = height.unwrap_or(0);
            *upper = Some(upper.map_or(height, |u| u.min(height)));
        }
        Ok(())
    }
}

fn canonical_integer(digits: &str) -> &str {
    match digits.trim_start_matches('0') {
        "" => "0",
        n => n,
    }
}

fn hash_error(message: impl std::fmt::Display) -> Error {
    Error::Query(format!(
        "error during searching for a hash in the query: {message}"
    ))
}

/// Decodes hexadecimal with the messages of Go's `encoding/hex`.
pub(crate) fn decode_hex(text: &str) -> std::result::Result<Vec<u8>, String> {
    let digit = |b: u8| {
        let ch = char::from(b);
        ch.to_digit(16).map(|d| d as u8).ok_or_else(|| {
            let code = format!("encoding/hex: invalid byte: U+{b:04X}");
            // Go shows the character only when it prints.
            match ch.is_control() || matches!(ch, '\u{a0}' | '\u{ad}') {
                true => code,
                false => format!("{code} '{ch}'"),
            }
        })
    };
    let digits = text
        .bytes()
        .map(digit)
        .collect::<std::result::Result<Vec<_>, _>>()?;
    if digits.len() % 2 == 1 {
        return Err("encoding/hex: odd length hex string".into());
    }
    Ok(digits
        .chunks(2)
        .map(|pair| pair[0] << 4 | pair[1])
        .collect())
}

#[cfg(test)]
#[path = "plan_test.rs"]
mod tests;
