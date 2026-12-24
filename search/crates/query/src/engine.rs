//! Transaction and block search: exact totals, one page of results.

use std::cell::Cell;

use nibiru_search_codec::require;
use nibiru_search_types::{Error, Position, Result, TxRecord};

use crate::filter::TxFilter;
use crate::plan::{plan_block, plan_tx, Heights, Plan, Predicate, Source};
use crate::scan::ScanStore;
use crate::stream::{edge, Context, Intersection, Meter, Scope, Target};
use crate::syntax::{parse, Condition, UNSUPPORTED_OR};
use crate::value::Test;

const DEFAULT_PER_PAGE: u64 = 30;
const MAX_PER_PAGE: u64 = 100;

/// Which page to return, with the raw RPC arguments. `per_page` is clamped as
/// the Go node does it. A `page` outside the result is an error.
#[derive(Clone, Copy, Debug, Default)]
pub struct PageRequest {
    pub page: Option<i64>,
    pub per_page: Option<i64>,
    /// Newest first.
    pub reverse: bool,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Page<T> {
    pub items: Vec<T>,
    /// Matches on all pages.
    pub total: u64,
    /// Heights that were searched, all of them indexed. A query without an
    /// upper bound stops at the last indexed height, which can be behind the
    /// chain. `None` means that no indexed height fits the bounds.
    pub heights: Option<(u64, u64)>,
}

/// Reads the `order_by` argument into `PageRequest::reverse`. Transactions
/// default to ascending and blocks to descending order.
pub fn parse_order(order_by: &str, default_reverse: bool) -> Result<bool> {
    match order_by {
        "" => Ok(default_reverse),
        "asc" => Ok(false),
        "desc" => Ok(true),
        _ => Err(Error::Query(
            "expected order_by to be either `asc` or `desc` or empty".into(),
        )),
    }
}

/// Runs searches on a store. Memory depends on the query and the page size, not
/// on the number of matches.
#[derive(Clone, Copy)]
pub struct Engine<'a> {
    pub store: &'a dyn ScanStore,
    /// Lowest height that is meant to be indexed. A search without a lower
    /// bound starts here.
    pub first: u64,
    /// Latest height of the chain. An upper bound above it means "up to the
    /// last indexed height". Use `u64::MAX` while it is unknown.
    pub latest: u64,
    /// Called at regular intervals. An error stops the search and is returned,
    /// so this is the place for deadlines and cancellation.
    pub check: &'a dyn Fn() -> Result<()>,
}

impl<'a> Engine<'a> {
    /// `tx_search` with a query string. Returns heights with their receipts.
    pub fn tx_search(
        &self,
        query: &str,
        page: PageRequest,
    ) -> Result<Page<(u64, TxRecord)>> {
        let mut plan = plan_tx(conditions(
            query,
            "error during parsing conditions from query",
        )?)?;
        if plan.empty {
            return Pager::new(page).finish(None);
        }
        if let Some(hash) = &plan.hash {
            return self.tx_by_hash_query(hash, &plan, page);
        }
        if plan.predicates.is_empty() {
            plan.predicates.push(Predicate {
                source: Source::TxHeight,
                test: Test::Exists,
            });
        }
        let Some(heights) = self.resolve(&plan.heights)? else {
            return Pager::new(page).finish(None);
        };
        let meter = self.meter();
        let context = self.context(heights, page.reverse, &meter);
        let total = match &plan.predicates[..] {
            [Predicate {
                source: Source::Attribute { kind, key },
                test: Test::Equals(value),
            }] => self
                .store
                .count_txs(kind, key, value, heights, self.check)?,
            _ => None,
        };
        let matches = Intersection::new(context, Scope::Tx, &plan.predicates)?;
        self.collect_txs(matches, context, page, total, |_, _| Ok(true))
    }

    /// `tx_search` with a structured filter.
    pub fn tx_filter(
        &self,
        filter: &TxFilter,
        page: PageRequest,
    ) -> Result<Page<(u64, TxRecord)>> {
        let (bounds, groups) = filter.plan()?;
        if let Some(hash) = filter.decode_hash()? {
            let mut pager = Pager::new(page);
            if let Some((height, tx)) = self.find(&hash, &bounds)? {
                let upper = bounds.upper.unwrap_or(u64::MAX);
                if (bounds.lower..=upper).contains(&height)
                    && filter.matches_events(&tx)
                {
                    pager.offer(|| (height, tx));
                }
            }
            return pager.finish(None);
        }
        let Some(heights) = self.resolve(&bounds)? else {
            return Pager::new(page).finish(None);
        };
        let meter = self.meter();
        let context = self.context(heights, page.reverse, &meter);
        let all = [Predicate {
            source: Source::TxHeight,
            test: Test::Exists,
        }];
        let matches = match groups.is_empty() {
            true => Intersection::new(context, Scope::Tx, &all)?,
            false => Intersection::of_events(context, &groups)?,
        };
        let needs_receipts = filter.needs_receipts();
        self.collect_txs(matches, context, page, None, |height, index| {
            if !needs_receipts {
                return Ok(true);
            }
            (self.check)()?;
            Ok(filter.matches_events(&self.load(height, index)?))
        })
    }

    /// `block_search`. Returns heights whose block has one event that matches
    /// every condition.
    pub fn block_search(
        &self,
        query: &str,
        page: PageRequest,
    ) -> Result<Page<u64>> {
        let plan =
            plan_block(conditions(query, "failed to parse query conditions")?)?;
        let mut pager = Pager::new(page);
        let heights = if plan.empty {
            None
        } else {
            self.resolve(&plan.heights)?
        };
        let Some((from, to)) = heights else {
            return pager.finish(None);
        };
        if plan.predicates.is_empty() {
            return pager.finish_range(from, to);
        }
        let meter = self.meter();
        let context = self.context((from, to), page.reverse, &meter);
        let mut matches =
            Intersection::new(context, Scope::BlockEvent, &plan.predicates)?;
        let mut target = start(context);
        while let Some(p) = matches.seek(target)? {
            pager.offer(|| p.height);
            target = Target::after(edge(p.height, !page.reverse));
        }
        pager.finish(heights)
    }

    /// Finds a transaction. `None` means that no block within the bounds has
    /// it, and that all of them are indexed.
    fn find(
        &self,
        hash: &[u8; 32],
        bounds: &Heights,
    ) -> Result<Option<(u64, TxRecord)>> {
        if let Some(found) = self.store.tx_by_hash(hash)? {
            return Ok(Some(found));
        }
        // It may still be in a block that is not indexed yet.
        self.resolve(bounds)?;
        // Or its block was indexed since the first lookup. Coverage only grows,
        // so this one is conclusive.
        self.store.tx_by_hash(hash)
    }

    fn tx_by_hash_query(
        &self,
        hash: &[u8],
        plan: &Plan,
        page: PageRequest,
    ) -> Result<Page<(u64, TxRecord)>> {
        if hash.is_empty() {
            let message = "error while retrieving the result: transaction hash cannot be empty";
            return Err(Error::Query(message.into()));
        }
        let mut pager = Pager::new(page);
        // A value of another length is not the hash of any transaction.
        let Ok(hash) = hash.try_into() else {
            return pager.finish(None);
        };
        let Some((height, tx)) = self.find(hash, &plan.heights)? else {
            return pager.finish(None);
        };
        if (plan.heights.lower..=plan.heights.upper.unwrap_or(u64::MAX))
            .contains(&height)
        {
            let position = Position {
                height,
                tx: Some(tx.index),
                event: None,
            };
            let meter = self.meter();
            let context = self.context((height, height), false, &meter);
            let matched = plan.predicates.is_empty()
                || Intersection::new(context, Scope::Tx, &plan.predicates)?
                    .seek(Target::at(position))?
                    == Some(position);
            if matched {
                pager.offer(|| (height, tx));
            }
        }
        pager.finish(None)
    }

    /// Counts all matches and then loads the receipts of the requested page.
    /// With a known `total` it stops reading matches when the page is full.
    fn collect_txs(
        &self,
        mut matches: Intersection<'_>,
        context: Context<'_>,
        page: PageRequest,
        total: Option<u64>,
        verify: impl Fn(u64, u32) -> Result<bool>,
    ) -> Result<Page<(u64, TxRecord)>> {
        let mut pager = Pager::new(page);
        let mut target = start(context);
        let mut enough = u64::MAX;
        if let Some(total) = total {
            pager.check_page(total)?;
            enough = total.min(pager.skip.saturating_add(pager.per_page));
        }
        while pager.total < enough {
            let Some(p) = matches.seek(target)? else {
                break;
            };
            target = Target::after(p);
            let Position {
                height,
                tx: Some(index),
                ..
            } = p
            else {
                continue;
            };
            if self.store.is_canonical(height, index)? && verify(height, index)?
            {
                pager.offer(|| (height, index));
            }
        }
        pager.total = total.unwrap_or(pager.total);
        let Page {
            items,
            total,
            heights,
        } = pager.finish(Some(context.heights))?;
        let load = |(height, index)| Ok((height, self.load(height, index)?));
        let items = items.into_iter().map(load).collect::<Result<_>>()?;
        Ok(Page {
            items,
            total,
            heights,
        })
    }

    fn load(&self, height: u64, index: u32) -> Result<TxRecord> {
        self.store.tx(height, index)?.ok_or_else(|| {
            Error::Storage(format!(
                "indexed transaction {height}/{index} has no record"
            ))
        })
    }

    fn meter(&self) -> Meter<'a> {
        Meter {
            check: self.check,
            reads: Cell::new(0),
        }
    }

    fn context<'c>(
        &self,
        heights: (u64, u64),
        reverse: bool,
        meter: &'c Meter<'c>,
    ) -> Context<'c>
    where
        'a: 'c,
    {
        Context {
            store: self.store,
            heights,
            reverse,
            meter,
        }
    }

    /// Turns the bounds into a range and requires all of it to be indexed.
    /// Without a lower bound the range starts at `first`, and without an upper
    /// bound, or with one above `latest`, it ends at the last indexed height.
    /// Clients poll for new transactions above that height, so such a search is
    /// empty. An upper bound that the chain has and the index lacks is an error.
    /// So is `=` on any height above the index, even above `latest`, because the
    /// chain may have grown since the caller asked.
    /// Returns `None` when there is nothing to search.
    fn resolve(&self, bounds: &Heights) -> Result<Option<(u64, u64)>> {
        let covered = self.store.coverage()?;
        let head = covered.last().map(|range| range.1);
        let latest = head.map_or(self.latest, |head| head.max(self.latest));
        let from = match (bounds.lower, bounds.upper) {
            (0, Some(upper)) if upper < self.first => 1,
            (0, _) => self.first,
            (lower, _) => lower,
        };
        if bounds.upper.is_some_and(|upper| upper < from) {
            return Ok(None);
        }
        if head.is_none_or(|head| from > head) {
            let open =
                !bounds.exact && bounds.upper.is_none_or(|upper| upper > latest);
            if head.is_some() && bounds.lower > 0 && open {
                return Ok(None);
            }
            let to = bounds.upper.unwrap_or(latest).min(latest).max(from);
            return Err(Error::NotCovered { from, to });
        }
        let to = match bounds.upper {
            Some(upper) if upper <= latest => upper,
            // No upper bound inside the chain means everything indexed so far.
            _ => head.unwrap_or(from),
        };
        require(&covered, from, to)?;
        Ok(Some((from, to)))
    }
}

/// Parses a query. The node finds OR after parsing and names that step.
fn conditions(query: &str, step: &str) -> Result<Vec<Condition>> {
    parse(query).map_err(|e| match e {
        Error::Query(m) if m == UNSUPPORTED_OR => {
            Error::Query(format!("{step}: {m}"))
        }
        e => e,
    })
}

fn start(context: Context<'_>) -> Target {
    let (from, to) = context.heights;
    Target::at(if context.reverse {
        edge(to, true)
    } else {
        edge(from, false)
    })
}

/// Counts matches and keeps those of one page.
struct Pager<T> {
    request: PageRequest,
    per_page: u64,
    skip: u64,
    total: u64,
    items: Vec<T>,
}

impl<T> Pager<T> {
    fn new(request: PageRequest) -> Self {
        let per_page = match request.per_page.map(u64::try_from) {
            None | Some(Err(_) | Ok(0)) => DEFAULT_PER_PAGE,
            Some(Ok(n)) => n.min(MAX_PER_PAGE),
        };
        let page = request.page.unwrap_or(1).max(1).unsigned_abs();
        let skip = (page - 1).saturating_mul(per_page);
        Pager {
            request,
            per_page,
            skip,
            total: 0,
            items: Vec::new(),
        }
    }

    fn offer(&mut self, item: impl FnOnce() -> T) {
        if self.total >= self.skip && self.total - self.skip < self.per_page {
            self.items.push(item());
        }
        self.total += 1;
    }

    fn check_page(&self, total: u64) -> Result<()> {
        let pages = total.div_ceil(self.per_page).max(1);
        if let Some(page) = self.request.page {
            if page < 1 || page.unsigned_abs() > pages {
                return Err(Error::Query(format!(
                    "page should be within [1, {pages}] range, given {page}"
                )));
            }
        }
        Ok(())
    }

    fn finish(self, heights: Option<(u64, u64)>) -> Result<Page<T>> {
        self.check_page(self.total)?;
        Ok(Page {
            items: self.items,
            total: self.total,
            heights,
        })
    }
}

impl Pager<u64> {
    /// Every height of the range matches, so only the page is enumerated.
    fn finish_range(mut self, from: u64, to: u64) -> Result<Page<u64>> {
        self.total = (to - from).saturating_add(1);
        let end = self.total.min(self.skip.saturating_add(self.per_page));
        let reverse = self.request.reverse;
        self.items = (self.skip..end)
            .map(|i| if reverse { to - i } else { from + i })
            .collect();
        self.finish(Some((from, to)))
    }
}

#[cfg(test)]
#[path = "engine_test.rs"]
mod tests;
