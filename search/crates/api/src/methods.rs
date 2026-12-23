//! The RPC methods, without transport.

use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use nibiru_search_evm::EvmIndex;
use nibiru_search_query::{
    parse, parse_order, Arg, Condition, EventGroup, Op, PageRequest, TxFilter,
};
use nibiru_search_store::{Engine, Store};
use nibiru_search_types::{Error, Result, SearchStore, TxRecord};
use serde::Serialize;
use serde_json::value::RawValue;

use crate::args::Args;
use crate::events::{attributes, event_search, HeightRange};
use crate::json::{encode, hash, Tx, TxProof, TxSearch};
use crate::node::Node;
use crate::pause::OncePerSecond;

const MAX_FILTER_LENGTH: usize = 16 * 1024;
/// How long the chain's height may be unknown before `health` fails.
const MAX_SILENCE: Duration = Duration::from_secs(30);

pub struct Method {
    pub name: &'static str,
    pub args: &'static [&'static str],
    /// Arguments an array of parameters may fill.
    pub positional: usize,
    /// Whether calls count against the search limit.
    pub search: bool,
}

impl Method {
    /// A `tx` call without a proof reads a few keys, so slow searches must not
    /// keep it waiting.
    pub(crate) fn needs_place(&self, args: &Args) -> bool {
        self.search && (self.name != "tx" || args.bool("prove").unwrap_or(false))
    }
}

pub const METHODS: &[Method] = &[
    Method {
        name: "tx",
        args: &["hash", "prove"],
        positional: 2,
        search: true,
    },
    Method {
        name: "tx_search",
        args: &["query", "prove", "page", "per_page", "order_by", "filter"],
        positional: 5,
        search: true,
    },
    Method {
        name: "block_search",
        args: &["query", "page", "per_page", "order_by"],
        positional: 4,
        search: true,
    },
    Method {
        name: "event_search",
        args: &["filter", "cursor", "limit"],
        positional: 3,
        search: true,
    },
    Method {
        name: "health",
        args: &[],
        positional: 0,
        search: false,
    },
    Method {
        name: "coverage",
        args: &[],
        positional: 0,
        search: false,
    },
];

#[derive(Debug)]
pub enum Failure {
    /// An argument has the wrong type.
    Params(String),
    /// The search itself failed.
    Call(String),
}

impl From<Error> for Failure {
    fn from(e: Error) -> Self {
        Failure::Call(match e {
            // The message is already the one of the Go node.
            Error::Query(message) => message,
            other => other.to_string(),
        })
    }
}

fn call_error<T>(message: &str) -> std::result::Result<T, Failure> {
    Err(Failure::Call(message.into()))
}

/// What the ingesting side reports to the API.
#[derive(Default)]
pub struct Progress {
    /// Highest height the node could serve, zero while unknown.
    pub latest: AtomicU64,
    /// Keys read from the index since the start.
    pub keys_read: Arc<AtomicU64>,
    seen: Mutex<Option<Instant>>,
    /// Every search above the known height asks the node, and can fail.
    failures: OncePerSecond,
}

impl Progress {
    /// Records an answer from the node.
    pub fn saw(&self, latest: u64) {
        self.latest.fetch_max(latest, Ordering::Relaxed);
        *self.seen.lock().unwrap_or_else(|e| e.into_inner()) =
            Some(Instant::now());
    }

    fn silent(&self) -> bool {
        let seen = *self.seen.lock().unwrap_or_else(|e| e.into_inner());
        seen.is_none_or(|at| at.elapsed() > MAX_SILENCE)
    }
}

pub struct Api<E> {
    pub store: Arc<Store<E>>,
    pub evm: Arc<EvmIndex>,
    pub node: Node,
    pub progress: Arc<Progress>,
    /// Lowest height that searches cover.
    pub first_height: u64,
    /// Blocks the index may be behind before `health` fails.
    pub max_lag: u64,
}

impl<E: Engine> Api<E> {
    /// Runs a method and returns its result as JSON, and whether clients may
    /// keep it because it cannot change. `check` stops the search with the error
    /// it returns. Requests to the node end at `deadline`.
    pub fn call(
        &self,
        method: &str,
        args: &Args,
        deadline: Instant,
        check: &dyn Fn() -> Result<()>,
    ) -> std::result::Result<(String, bool), Failure> {
        let result = match method {
            "tx" => {
                let hash = args.bytes("hash").map_err(Failure::Params)?;
                let prove = args.bool("prove").map_err(Failure::Params)?;
                return self.tx(&hash, prove, deadline, check);
            }
            "tx_search" => self.tx_search(args, deadline, check),
            "block_search" => self.block_search(args, deadline, check),
            "event_search" => {
                let filter =
                    args.event_filter("filter").map_err(Failure::Params)?;
                let cursor = args
                    .string("cursor")
                    .map_err(Failure::Params)?
                    .unwrap_or_default();
                let limit =
                    args.int("limit").map_err(Failure::Params)?.unwrap_or(0);
                let Some(filter) = filter else {
                    return call_error("event_search requires a filter");
                };
                Ok(encode(&event_search(
                    &self.store,
                    &filter,
                    &cursor,
                    limit,
                    check,
                )?))
            }
            "health" => self.health(),
            _ => self.coverage(),
        }?;
        Ok((result, false))
    }

    /// Adds the last indexed height to a coverage error, so that a client can
    /// ask for less or try again.
    fn explain<T>(&self, result: Result<T>) -> Result<T> {
        result.or_else(|e| {
            if !matches!(e, Error::NotCovered { .. }) {
                return Err(e);
            }
            let head = self.store.coverage()?.last().map(|range| range.1);
            Err(Error::Query(match head {
                Some(head) => format!("{e}, the last indexed height is {head}"),
                None => format!("{e}, nothing is indexed yet"),
            }))
        })
    }

    /// Whether no height is missing below the newest indexed one. Until then a
    /// transaction may have a later inclusion in a block that is missing.
    fn complete(&self) -> Result<bool> {
        Ok(
            matches!(self.store.coverage()?[..], [(from, _)] if from <= self.first_height),
        )
    }

    /// The engine for a search up to `upper`. If that is above the height last
    /// heard of, the node is asked first. Otherwise a block that was committed
    /// since would be left out without an error. If the node does not answer,
    /// nobody knows whether the index has everything.
    fn engine<'a>(
        &'a self,
        upper: Option<u64>,
        deadline: Instant,
        check: &'a dyn Fn() -> Result<()>,
    ) -> Result<nibiru_search_query::Engine<'a>> {
        let served = self.progress.latest.load(Ordering::Relaxed);
        if served > 0 && upper.is_some_and(|upper| upper > served + 1) {
            match self.node.height(deadline, check) {
                Ok(tip) => self.progress.saw(tip.saturating_sub(1)),
                Err(e) => {
                    check()?;
                    if self.progress.failures.allows() {
                        eprintln!("{e}");
                    }
                    let head =
                        self.store.coverage()?.last().map_or(0, |range| range.1);
                    let (from, to) = (head + 1, upper.unwrap_or(head));
                    if to >= from {
                        return self
                            .explain(Err(Error::NotCovered { from, to }));
                    }
                }
            }
        }
        let latest = match self.progress.latest.load(Ordering::Relaxed) {
            // Unknown, so a search must not stop short of its upper bound.
            0 => u64::MAX,
            // The chain has one more block, which the node cannot serve before
            // the next one is committed.
            served => served + 1,
        };
        let first = self.first_height;
        Ok(nibiru_search_query::Engine {
            store: &*self.store,
            first,
            latest,
            check,
        })
    }

    fn tx(
        &self,
        wanted: &[u8],
        prove: bool,
        deadline: Instant,
        check: &dyn Fn() -> Result<()>,
    ) -> std::result::Result<(String, bool), Failure> {
        if wanted.is_empty() {
            return call_error("transaction hash cannot be empty");
        }
        // Before the lookup, or a gap that closes meanwhile would look complete.
        let complete = self.complete()?;
        // No transaction has a hash of another length.
        let find = || match wanted.try_into() {
            Ok(hash) => self.store.tx_by_hash(hash),
            Err(_) => Ok(None),
        };
        let mut found = find()?;
        if found.is_none() {
            // The transaction can be in a block that is not indexed yet.
            let covered = self.store.coverage()?;
            let latest = match self.progress.latest.load(Ordering::Relaxed) {
                0 => self.node.height(deadline, check)?.saturating_sub(1),
                latest => latest,
            };
            let head = covered.last().map_or(0, |range| range.1);
            let head = head.max(latest).max(self.first_height);
            self.explain(nibiru_search_codec::require(
                &covered,
                self.first_height,
                head,
            ))?;
            // Or its block was indexed since the first lookup. Coverage only
            // grows, so this one is conclusive.
            found = find()?;
        }
        let Some((height, tx)) = found else {
            return call_error(&format!("tx ({}) not found", hash(wanted)));
        };
        let proof = if prove {
            self.proof(height, &tx, deadline, check)?
        } else {
            None
        };
        // A failed transaction can be included again, unless it failed after its
        // sequence was used, which the result does not say. Then the hash stands
        // for the later inclusion.
        Ok((
            encode(&Tx::new(height, &tx, proof)),
            complete && tx.code == 0,
        ))
    }

    /// `None` if the node no longer has the block, as in Go.
    fn proof(
        &self,
        height: u64,
        tx: &TxRecord,
        deadline: Instant,
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Option<TxProof>> {
        let Some(txs) = self.node.txs(height, deadline, check)? else {
            return Ok(None);
        };
        let index = tx.index as usize;
        if txs.get(index) != Some(&tx.bytes) {
            let message = format!(
                "block {height}: the node has another transaction {index}"
            );
            return Err(Error::Source(message));
        }
        Ok(Some(TxProof::new(&txs, index)))
    }

    fn tx_search(
        &self,
        args: &Args,
        deadline: Instant,
        check: &dyn Fn() -> Result<()>,
    ) -> std::result::Result<String, Failure> {
        let query = args.string("query").map_err(Failure::Params)?;
        let prove = args.bool("prove").map_err(Failure::Params)?;
        let mut page = page(args)?;
        let order = args
            .string("order_by")
            .map_err(Failure::Params)?
            .unwrap_or_default();
        let filter = args.tx_filter("filter").map_err(Failure::Params)?;

        let upper = match (&query, &filter) {
            (Some(query), _) => upper_bound(query, "tx.height"),
            (_, Some(filter)) => {
                u64::try_from(filter.max_height).ok().filter(|&max| max > 0)
            }
            _ => None,
        };
        let engine = self.engine(upper, deadline, check)?;
        let search = |page: PageRequest| match (&query, &filter) {
            (Some(query), None) => self.explain(engine.tx_search(query, page)),
            (None, Some(filter)) => {
                limit_filter(filter)?;
                self.explain(engine.tx_filter(filter, page))
            }
            _ => Err(Error::Query(
                "provide exactly one of query or filter".into(),
            )),
        };
        match parse_order(&order, false) {
            Ok(reverse) => page.reverse = reverse,
            Err(e) => {
                // Go reports what is wrong with the search first.
                search(PageRequest::default())?;
                return Err(e.into());
            }
        }
        let found = search(page)?;
        let mut txs = Vec::with_capacity(found.items.len());
        for (height, tx) in &found.items {
            let proof = if prove {
                self.proof(*height, tx, deadline, check)?
            } else {
                None
            };
            txs.push(Tx::new(*height, tx, proof));
        }
        Ok(encode(&TxSearch {
            txs,
            total_count: found.total.to_string(),
        }))
    }

    fn block_search(
        &self,
        args: &Args,
        deadline: Instant,
        check: &dyn Fn() -> Result<()>,
    ) -> std::result::Result<String, Failure> {
        #[derive(Serialize)]
        struct BlockSearch {
            blocks: Vec<Box<RawValue>>,
            total_count: String,
        }
        let query = args
            .string("query")
            .map_err(Failure::Params)?
            .unwrap_or_default();
        let mut page = page(args)?;
        let order = args
            .string("order_by")
            .map_err(Failure::Params)?
            .unwrap_or_default();

        let upper = upper_bound(&query, "block.height");
        let engine = self.engine(upper, deadline, check)?;
        match parse_order(&order, true) {
            Ok(reverse) => page.reverse = reverse,
            Err(e) => {
                self.explain(
                    engine.block_search(&query, PageRequest::default()),
                )?;
                return Err(e.into());
            }
        }
        let found = self.explain(engine.block_search(&query, page))?;
        let mut blocks = Vec::with_capacity(found.items.len());
        for height in found.items {
            // Go also leaves out blocks that the node has pruned.
            blocks.extend(self.node.block(height, deadline, check)?);
        }
        Ok(encode(&BlockSearch {
            blocks,
            total_count: found.total.to_string(),
        }))
    }

    /// Go's empty result while the index keeps up with the chain. Missing
    /// history does not count, since the service answers for the rest.
    fn health(&self) -> std::result::Result<String, Failure> {
        let head = self.store.coverage()?.last().map(|range| range.1);
        let latest = self.progress.latest.load(Ordering::Relaxed);
        match head {
            None => call_error("no block is indexed yet"),
            Some(_) if self.progress.silent() => {
                call_error("the node has not reported its height recently")
            }
            Some(head) if latest.saturating_sub(head) > self.max_lag => {
                call_error(&format!(
                    "indexed up to height {head}, the chain is at {latest}"
                ))
            }
            Some(head) => {
                let evm = self.evm.coverage()?.last().map_or(0, |range| range.1);
                if head.saturating_sub(evm) > self.max_lag {
                    return call_error(&format!(
                        "indexed Ethereum logs up to height {evm}, the index is at {head}"
                    ));
                }
                Ok("{}".into())
            }
        }
    }

    fn coverage(&self) -> std::result::Result<String, Failure> {
        #[derive(Serialize)]
        struct Coverage {
            #[serde(flatten)]
            highest: Option<Highest>,
            coverage: Vec<HeightRange>,
            first_height: String,
            latest_height: String,
            missing_heights: String,
            evm_coverage: Vec<HeightRange>,
            keys_read: String,
        }
        /// The newest indexed block, so that a client can tell whether its node
        /// follows the same chain. Absent while nothing is indexed.
        #[derive(Serialize)]
        struct Highest {
            chain_id: String,
            highest_height: String,
            highest_hash: String,
        }
        let covered = self.store.coverage()?;
        let first = self.first_height;
        let head = covered.last().map_or(0, |range| range.1);
        let highest = self.store.block_head(head)?.map(|block| Highest {
            chain_id: block.chain_id,
            highest_height: head.to_string(),
            highest_hash: hash(&block.hash),
        });
        let latest = self.progress.latest.load(Ordering::Relaxed).max(head);
        let missing = nibiru_search_codec::gaps(&covered, first, latest);
        let ranges = |covered: &[(u64, u64)]| {
            covered
                .iter()
                .map(|range| HeightRange(range.0, range.1))
                .collect()
        };
        Ok(encode(&Coverage {
            highest,
            coverage: ranges(&covered),
            first_height: first.to_string(),
            latest_height: latest.to_string(),
            missing_heights: missing
                .map(|(from, to)| to - from + 1)
                .sum::<u64>()
                .to_string(),
            evm_coverage: ranges(&self.evm.coverage()?),
            keys_read: self
                .progress
                .keys_read
                .load(Ordering::Relaxed)
                .to_string(),
        }))
    }
}

/// The highest height that a query allows. The engine reports a query that is
/// not valid.
fn upper_bound(query: &str, key: &str) -> Option<u64> {
    let bound = |c: Condition| match (c.op, c.arg) {
        (Op::Eq | Op::Le, Arg::Number(n)) if c.tag == key => n.parse().ok(),
        (Op::Lt, Arg::Number(n)) if c.tag == key => {
            n.parse::<u64>().ok()?.checked_sub(1)
        }
        _ => None,
    };
    parse(query).ok()?.into_iter().filter_map(bound).min()
}

fn page(args: &Args) -> std::result::Result<PageRequest, Failure> {
    let page = args.int("page").map_err(Failure::Params)?;
    let per_page = args.int("per_page").map_err(Failure::Params)?;
    Ok(PageRequest {
        page,
        per_page,
        reverse: false,
    })
}

/// The limit applies to the filter as Go would write it.
fn limit_filter<'a>(filter: &'a TxFilter) -> Result<()> {
    #[derive(Serialize)]
    struct Filter<'a> {
        #[serde(skip_serializing_if = "str::is_empty")]
        hash: &'a str,
        #[serde(skip_serializing_if = "is_zero")]
        min_height: i64,
        #[serde(skip_serializing_if = "is_zero")]
        max_height: i64,
        #[serde(skip_serializing_if = "Vec::is_empty")]
        events: Vec<Group<'a>>,
    }
    #[derive(Serialize)]
    struct Group<'a> {
        r#type: &'a str,
        #[serde(
            skip_serializing_if = "<[_]>::is_empty",
            serialize_with = "attributes"
        )]
        attributes: &'a [nibiru_search_query::AttributeFilter],
    }
    fn is_zero(n: &i64) -> bool {
        *n == 0
    }
    let group = |g: &'a EventGroup| Group {
        r#type: &g.kind,
        attributes: &g.attributes,
    };
    let encoded = encode(&Filter {
        hash: &filter.hash,
        min_height: filter.min_height,
        max_height: filter.max_height,
        events: filter.events.iter().map(group).collect(),
    });
    if encoded.len() > MAX_FILTER_LENGTH {
        let message = "maximum structured transaction filter length exceeded";
        return Err(Error::Query(message.into()));
    }
    Ok(())
}
