//! Intersection of index streams in chain order. Each stream holds one item,
//! so memory depends on the number of conditions and not on the matches.

use std::cell::Cell;
use std::cmp::Ordering;
use std::iter::Peekable;

use nibiru_search_types::{Position, Result};

use crate::plan::{Predicate, Source};
use crate::scan::{EventsOf, ScanStore, MAX_SCAN_HEIGHTS};
use crate::value::Test;

/// An index stream that is behind its target reads this many items one by one,
/// then reopens at the target height.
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

impl Context<'_> {
    fn start(&self) -> u64 {
        if self.reverse {
            self.heights.1
        } else {
            self.heights.0
        }
    }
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
        if reads.is_multiple_of(CHECK_EVERY) {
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

/// The first or last position that `height` can have.
pub(crate) fn edge(height: u64, last: bool) -> Position {
    let part = last.then_some(u32::MAX);
    Position {
        height,
        tx: part,
        event: part,
    }
}

type RawIter<'a> = Box<dyn Iterator<Item = Result<(Position, bool)>> + 'a>;

/// The answer of a stream that was asked for a target.
enum Found {
    /// The first candidate at or after the target, and it matches.
    Match(Position),
    /// Nothing matches before this later target. Other streams can skip ahead.
    Skip(Target),
    End,
}

/// One predicate as a stream of candidates.
struct Cursor<'a> {
    context: Context<'a>,
    scope: Scope,
    predicate: &'a Predicate,
    raw: Peekable<RawIter<'a>>,
    /// The next height to open once `raw` ends, and how many to open at once.
    next: Option<u64>,
    run: u64,
    /// The last candidate that was read, and whether it matches.
    current: Option<(Position, bool)>,
}

impl<'a> Cursor<'a> {
    fn new(
        context: Context<'a>,
        scope: Scope,
        predicate: &'a Predicate,
    ) -> Self {
        let raw: RawIter<'a> = Box::new(std::iter::empty());
        let next = Some(context.start());
        let run = if predicate.is_scan() { 1 } else { u64::MAX };
        let raw = raw.peekable();
        Cursor {
            context,
            scope,
            predicate,
            raw,
            next,
            run,
            current: None,
        }
    }

    fn seek(&mut self, target: Target) -> Result<Found> {
        let reverse = self.context.reverse;
        let mut behind = 0;
        loop {
            if let Some((p, matched)) = self.current {
                if !target.passed(p, reverse) {
                    return Ok(match matched {
                        true => Found::Match(p),
                        false => Found::Skip(Target::after(p)),
                    });
                }
            }
            self.current = None;
            self.context.meter.tick()?;
            let Some(item) = self.raw.next() else {
                let Some(next) = self.next else {
                    return Ok(Found::End);
                };
                let wanted = target.position.height;
                if in_order(wanted, next, reverse).is_lt() {
                    // Tell the others first. They may know a later target.
                    return Ok(Found::Skip(Target::at(edge(next, reverse))));
                }
                self.open(wanted)?;
                continue;
            };
            let (at, mut matched) = item?;
            if let Some(p) =
                self.scope.key(at).filter(|p| !target.passed(*p, reverse))
            {
                // Any item of the candidate may match.
                while !matched && self.next_is(p) {
                    self.context.meter.tick()?;
                    matched =
                        self.raw.next().transpose()?.is_some_and(|(_, m)| m);
                }
                self.current = Some((p, matched));
                continue;
            }
            behind += 1;
            if behind == GALLOP || self.predicate.is_scan() {
                behind = 0;
                self.skip_ahead(at, target)?;
            }
        }
    }

    fn next_is(&mut self, candidate: Position) -> bool {
        let scope = self.scope;
        matches!(self.raw.peek(), Some(Ok((p, _))) if scope.key(*p) == Some(candidate))
    }

    /// Reopens at the next height that can hold a candidate.
    fn skip_ahead(&mut self, at: Position, target: Target) -> Result<()> {
        let reverse = self.context.reverse;
        let mut height = target.position.height;
        if self.scope == Scope::BlockEvent && at.tx.is_some() && !reverse {
            // Block events come first, so this height has no more of them.
            height = height.max(at.height.saturating_add(1));
        }
        if in_order(at.height, height, reverse).is_lt() {
            self.open(height)?;
        }
        Ok(())
    }

    /// Opens a run of heights at `start`. Scans can cost a decoded record per
    /// height, so they begin with one height and grow while reading on.
    fn open(&mut self, start: u64) -> Result<()> {
        let Context {
            heights: (from, to),
            reverse,
            ..
        } = self.context;
        if self.predicate.is_scan() {
            let reads_on = self.next == Some(start);
            self.run = if reads_on {
                (self.run * 2).min(MAX_SCAN_HEIGHTS)
            } else {
                1
            };
        }
        let more = self.run - 1;
        let heights = match reverse {
            false => (start, start.saturating_add(more).min(to)),
            true => (start.saturating_sub(more).max(from), start),
        };
        self.next = match reverse {
            false => (heights.1 < to).then(|| heights.1 + 1),
            true => (heights.0 > from).then(|| heights.0 - 1),
        };
        // A record scan is slow enough to look at the clock each time.
        (self.context.meter.check)()?;
        self.raw =
            open(self.context, self.scope, self.predicate, heights)?.peekable();
        Ok(())
    }
}

fn open<'a>(
    context: Context<'a>,
    scope: Scope,
    predicate: &'a Predicate,
    heights: (u64, u64),
) -> Result<RawIter<'a>> {
    if heights.0 > heights.1 {
        return Ok(Box::new(std::iter::empty()));
    }
    let Context { store, reverse, .. } = context;
    let test = &predicate.test;
    Ok(match (&predicate.source, test) {
        (Source::TxHeight, _) => {
            let positions = store.tx_positions(heights, reverse)?;
            let accepts = move |p: Position| {
                *test == Test::Exists
                    || test.accepts(&p.height.to_string(), true)
            };
            Box::new(
                positions
                    .map(move |item| item.map(|p| (p, accepts(p))))
                    .fuse(),
            )
        }
        (Source::Attribute { kind, key }, Test::Equals(value)) => {
            let positions =
                store.positions(kind, key, value, heights, reverse)?;
            Box::new(positions.map(|item| item.map(|p| (p, true))).fuse())
        }
        (Source::Attribute { kind, key }, _) => {
            let events = match scope {
                Scope::BlockEvent => EventsOf::Blocks,
                Scope::Tx | Scope::TxEvent => EventsOf::Transactions,
            };
            let trim = events == EventsOf::Transactions;
            let values = store.scan(events, kind, key, heights, reverse)?;
            let values = values.map(move |item| {
                item.map(|(p, value)| (p, test.accepts(&value, trim)))
            });
            Box::new(values.fuse())
        }
    })
}

/// How early a predicate should run. Indexed ones go first, and among them the
/// one with the fewest items per height, because the first stream decides how
/// far the others can skip. Scans last: then they read only candidates.
type Cost = (bool, f64);

fn cost(
    context: Context<'_>,
    scope: Scope,
    predicate: &Predicate,
) -> Result<Cost> {
    if predicate.is_scan() {
        return Ok((true, 0.0));
    }
    let (from, to) = context.heights;
    let mut items = 0;
    let mut last = context.start();
    for item in open(context, scope, predicate, context.heights)?.take(SAMPLE) {
        context.meter.tick()?;
        last = item?.0.height;
        items += 1;
    }
    let heights = if items < SAMPLE {
        to - from
    } else {
        last.abs_diff(context.start())
    };
    Ok((false, items as f64 / (heights as f64 + 1.0)))
}

fn cheapest_first(a: &Cost, b: &Cost) -> Ordering {
    a.0.cmp(&b.0).then(a.1.total_cmp(&b.1))
}

enum Member<'a> {
    Predicate(Cursor<'a>),
    /// Predicates that must all match one event of the transaction.
    Event(Intersection<'a>),
}

impl Member<'_> {
    fn seek(&mut self, target: Target) -> Result<Found> {
        let group = match self {
            Member::Predicate(cursor) => return cursor.seek(target),
            Member::Event(group) => group,
        };
        let tx_of = |p: Position| Position { event: None, ..p };
        // Start before or after all events of the target transaction.
        let last = group.reverse != target.strictly_after;
        let event = last.then_some(u32::MAX);
        let mut inner = Target {
            position: Position {
                event,
                ..target.position
            },
            ..target
        };
        loop {
            match group.step(inner)? {
                Found::Match(p) => return Ok(Found::Match(tx_of(p))),
                Found::End => return Ok(Found::End),
                Found::Skip(t)
                    if tx_of(t.position) == tx_of(target.position) =>
                {
                    inner = t
                }
                Found::Skip(t) => {
                    return Ok(Found::Skip(Target::at(tx_of(t.position))))
                }
            }
        }
    }
}

/// Candidates that satisfy every member, in chain order.
pub(crate) struct Intersection<'a> {
    members: Vec<Member<'a>>,
    reverse: bool,
}

impl<'a> Intersection<'a> {
    pub fn new(
        context: Context<'a>,
        scope: Scope,
        predicates: &'a [Predicate],
    ) -> Result<Self> {
        Ok(Self::with_cost(context, scope, predicates)?.1)
    }

    fn with_cost(
        context: Context<'a>,
        scope: Scope,
        predicates: &'a [Predicate],
    ) -> Result<(Cost, Self)> {
        let mut members = Vec::with_capacity(predicates.len());
        for predicate in predicates {
            let cursor = Cursor::new(context, scope, predicate);
            members.push((
                cost(context, scope, predicate)?,
                Member::Predicate(cursor),
            ));
        }
        Ok(Self::ordered(context, members))
    }

    /// Transactions in which each group has an event that matches all of it.
    pub fn of_events(
        context: Context<'a>,
        groups: &'a [Vec<Predicate>],
    ) -> Result<Self> {
        let mut members = Vec::with_capacity(groups.len());
        for group in groups {
            let (cost, group) = Self::with_cost(context, Scope::TxEvent, group)?;
            members.push((cost, Member::Event(group)));
        }
        Ok(Self::ordered(context, members).1)
    }

    fn ordered(
        context: Context<'a>,
        mut members: Vec<(Cost, Member<'a>)>,
    ) -> (Cost, Self) {
        members.sort_by(|a, b| cheapest_first(&a.0, &b.0));
        let cost = members.first().map_or((true, 0.0), |member| member.0);
        let members = members.into_iter().map(|(_, member)| member).collect();
        (
            cost,
            Intersection {
                members,
                reverse: context.reverse,
            },
        )
    }

    /// The first candidate at or after the target that satisfies every member.
    pub fn seek(&mut self, mut target: Target) -> Result<Option<Position>> {
        loop {
            match self.step(target)? {
                Found::Match(p) => return Ok(Some(p)),
                Found::Skip(later) => target = later,
                Found::End => return Ok(None),
            }
        }
    }

    /// Asks each member once. Stops at the first that has nothing at the target.
    fn step(&mut self, target: Target) -> Result<Found> {
        for member in &mut self.members {
            match member.seek(target)? {
                Found::Match(p)
                    if p == target.position && !target.strictly_after => {}
                Found::Match(p) => return Ok(Found::Skip(Target::at(p))),
                other => return Ok(other),
            }
        }
        Ok(Found::Match(target.position))
    }
}
