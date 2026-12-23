//! Intersection of index streams in chain order. Each stream holds one item,
//! so memory depends on the number of conditions and not on the matches.

use std::cell::Cell;
use std::cmp::Ordering;
use std::iter::{Fuse, Peekable};

use nibiru_search_types::{Position, Result};

use crate::plan::{Predicate, Source};
use crate::scan::ScanStore;
use crate::value::Test;

/// A stream that is behind its target reads this many items one by one, then
/// reopens at the target height. Reopening costs about as much as this many
/// sequential reads.
const GALLOP: usize = 64;
/// Items read from each stream to estimate how dense it is.
const SAMPLE: usize = 64;
/// Index items read between two calls to the caller's check.
const CHECK_EVERY: u32 = 1024;

/// What has to satisfy all predicates at once.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Scope {
    /// One transaction. Different events of it may match different predicates.
    Tx,
    /// One block event.
    BlockEvent,
    /// One event of a transaction.
    TxEvent,
}

impl Scope {
    /// The position that identifies a candidate, or `None` when out of scope.
    fn key(self, p: Position) -> Option<Position> {
        match self {
            Scope::Tx => p.tx.map(|_| Position { event: None, ..p }),
            Scope::BlockEvent => p.tx.is_none().then_some(p),
            Scope::TxEvent => p.tx.map(|_| p),
        }
    }
}

/// Settings shared by all streams of one search.
#[derive(Clone, Copy)]
pub(crate) struct Context<'a> {
    pub store: &'a dyn ScanStore,
    pub heights: (u64, u64),
    pub reverse: bool,
    pub meter: &'a Meter<'a>,
}

/// Counts index reads and lets the caller stop a search.
pub(crate) struct Meter<'a> {
    pub check: &'a dyn Fn() -> Result<()>,
    pub reads: Cell<u32>,
}

impl Meter<'_> {
    fn tick(&self) -> Result<()> {
        let reads = self.reads.get().wrapping_add(1);
        self.reads.set(reads);
        if reads % CHECK_EVERY == 0 {
            (self.check)()
        } else {
            Ok(())
        }
    }
}

/// The first position a search still wants, or everything after it.
#[derive(Clone, Copy, Debug)]
pub(crate) struct Target {
    pub position: Position,
    pub strictly_after: bool,
}

impl Target {
    pub fn at(position: Position) -> Self {
        Target {
            position,
            strictly_after: false,
        }
    }

    pub fn after(position: Position) -> Self {
        Target {
            position,
            strictly_after: true,
        }
    }

    /// Whether the search already moved past `p`.
    fn passed(&self, p: Position, reverse: bool) -> bool {
        match in_order(p, self.position, reverse) {
            Ordering::Less => true,
            Ordering::Equal => self.strictly_after,
            Ordering::Greater => false,
        }
    }
}

fn in_order<T: Ord>(a: T, b: T, reverse: bool) -> Ordering {
    if reverse {
        b.cmp(&a)
    } else {
        a.cmp(&b)
    }
}

type RawIter<'a> = Box<dyn Iterator<Item = Result<(Position, bool)>> + 'a>;

/// One predicate as a stream of candidates and whether each one matches.
struct Cursor<'a> {
    context: Context<'a>,
    scope: Scope,
    predicate: &'a Predicate,
    raw: Peekable<Fuse<RawIter<'a>>>,
    current: Option<(Position, bool)>,
}

impl<'a> Cursor<'a> {
    fn new(
        context: Context<'a>,
        scope: Scope,
        predicate: &'a Predicate,
    ) -> Result<Self> {
        let raw = open(context, scope, predicate, context.heights)?
            .fuse()
            .peekable();
        Ok(Cursor {
            context,
            scope,
            predicate,
            raw,
            current: None,
        })
    }

    /// Moves to the first candidate at or after the target and tells whether it
    /// matches. A candidate that does not match still proves that nothing
    /// before it does, which lets the other streams skip ahead.
    fn seek(&mut self, target: Target) -> Result<Option<(Position, bool)>> {
        let reverse = self.context.reverse;
        if self
            .current
            .is_some_and(|(p, _)| !target.passed(p, reverse))
        {
            return Ok(self.current);
        }
        self.current = None;
        let mut behind = 0;
        while let Some(item) = self.next_raw()? {
            let (at, mut matched) = item;
            if let Some(p) =
                self.scope.key(at).filter(|p| !target.passed(*p, reverse))
            {
                // Any item of the candidate may match.
                while !matched && self.next_is(p) {
                    matched = self.next_raw()?.is_some_and(|(_, m)| m);
                }
                self.current = Some((p, matched));
                break;
            }
            behind += 1;
            if behind == GALLOP {
                behind = 0;
                self.skip_ahead(at, target)?;
            }
        }
        Ok(self.current)
    }

    fn next_raw(&mut self) -> Result<Option<(Position, bool)>> {
        self.context.meter.tick()?;
        self.raw.next().transpose()
    }

    fn next_is(&mut self, candidate: Position) -> bool {
        let scope = self.scope;
        matches!(self.raw.peek(), Some(Ok((p, _))) if scope.key(*p) == Some(candidate))
    }

    /// Reopens the index at the next height that can hold a candidate.
    fn skip_ahead(&mut self, at: Position, target: Target) -> Result<()> {
        let reverse = self.context.reverse;
        let mut height = target.position.height;
        if self.scope == Scope::BlockEvent && at.tx.is_some() && !reverse {
            // Block events come first, so this height has no more of them.
            height = height.max(at.height.saturating_add(1));
        }
        if in_order(at.height, height, reverse).is_lt() {
            let (from, to) = self.context.heights;
            let heights = if reverse {
                (from, height)
            } else {
                (height, to)
            };
            self.raw = open(self.context, self.scope, self.predicate, heights)?
                .fuse()
                .peekable();
        }
        Ok(())
    }
}

fn open<'a>(
    context: Context<'a>,
    scope: Scope,
    predicate: &'a Predicate,
    heights: (u64, u64),
) -> Result<RawIter<'a>> {
    let Context { store, reverse, .. } = context;
    let test = &predicate.test;
    Ok(match (&predicate.source, test) {
        (Source::TxHeight, _) => {
            let positions = store.tx_positions(heights, reverse)?;
            Box::new(positions.map(move |item| {
                item.map(|p| {
                    (
                        p,
                        *test == Test::Exists
                            || test.accepts(&p.height.to_string(), true),
                    )
                })
            }))
        }
        (Source::Attribute { kind, key }, Test::Equals(value)) => {
            let positions =
                store.positions(kind, key, value, heights, reverse)?;
            Box::new(positions.map(|item| item.map(|p| (p, true))))
        }
        (Source::Attribute { kind, key }, _) => {
            let values = store.scan(kind, key, heights, reverse)?;
            let trim = scope != Scope::BlockEvent;
            Box::new(values.map(move |item| {
                item.map(|(p, value)| (p, test.accepts(&value, trim)))
            }))
        }
    })
}

/// Index items per height near the start of the search. Sparse streams go
/// first, because they decide how far the others can skip.
fn density(context: Context<'_>, predicate: &Predicate) -> Result<f64> {
    let (from, to) = context.heights;
    let start = if context.reverse { to } else { from };
    let mut items = 0;
    let mut last = start;
    for item in
        open(context, Scope::Tx, predicate, context.heights)?.take(SAMPLE)
    {
        context.meter.tick()?;
        last = item?.0.height;
        items += 1;
    }
    let heights = if items < SAMPLE {
        to - from
    } else {
        last.abs_diff(start)
    };
    Ok(items as f64 / (heights as f64 + 1.0))
}

enum Member<'a> {
    Predicate(Cursor<'a>),
    /// Predicates that must all match one event of the transaction.
    Event(Intersection<'a>),
}

impl Member<'_> {
    fn seek(&mut self, target: Target) -> Result<Option<(Position, bool)>> {
        let group = match self {
            Member::Predicate(cursor) => return cursor.seek(target),
            Member::Event(group) => group,
        };
        // Cover either all events of the target transaction or none of them.
        let all = group.reverse != target.strictly_after;
        let event = all.then_some(u32::MAX);
        let position = Position {
            event,
            ..target.position
        };
        let found = group.seek(Target { position, ..target })?;
        Ok(found.map(|p| (Position { event: None, ..p }, true)))
    }
}

/// Candidates that satisfy every member, in chain order.
pub(crate) struct Intersection<'a> {
    members: Vec<Member<'a>>,
    reverse: bool,
    current: Option<Position>,
}

impl<'a> Intersection<'a> {
    pub fn new(
        context: Context<'a>,
        scope: Scope,
        predicates: &'a [Predicate],
    ) -> Result<Self> {
        let mut members = Vec::with_capacity(predicates.len());
        for predicate in predicates {
            // A lone stream has nothing to be ordered against.
            let density = if predicates.len() > 1 {
                density(context, predicate)?
            } else {
                0.0
            };
            members.push((
                density,
                Member::Predicate(Cursor::new(context, scope, predicate)?),
            ));
        }
        members.sort_by(|a, b| a.0.total_cmp(&b.0));
        let members = members.into_iter().map(|(_, member)| member).collect();
        Ok(Intersection {
            members,
            reverse: context.reverse,
            current: None,
        })
    }

    /// Transactions in which each group has an event that matches all of it.
    pub fn of_events(
        context: Context<'a>,
        groups: &'a [Vec<Predicate>],
    ) -> Result<Self> {
        let mut members = Vec::with_capacity(groups.len());
        for group in groups {
            members.push(Member::Event(Self::new(
                context,
                Scope::TxEvent,
                group,
            )?));
        }
        Ok(Intersection {
            members,
            reverse: context.reverse,
            current: None,
        })
    }

    /// The first candidate at or after the target that satisfies every member.
    pub fn seek(&mut self, mut target: Target) -> Result<Option<Position>> {
        if self
            .current
            .is_some_and(|p| !target.passed(p, self.reverse))
        {
            return Ok(self.current);
        }
        self.current = None;
        let mut agreed = 0;
        while agreed < self.members.len() {
            let Some((p, matched)) = self.members[agreed].seek(target)? else {
                return Ok(None);
            };
            if !matched {
                target = Target::after(p);
                agreed = 0;
            } else if !target.strictly_after && p == target.position {
                agreed += 1;
            } else {
                target = Target::at(p);
                agreed = 0;
            }
        }
        self.current = Some(target.position);
        Ok(self.current)
    }
}
