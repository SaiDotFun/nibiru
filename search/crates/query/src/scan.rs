//! Chain-order scans that the frozen `SearchStore` trait does not offer.

use nibiru_search_types::{Position, Result, SearchStore};

pub type PositionIter<'a> = Box<dyn Iterator<Item = Result<Position>> + 'a>;
pub type ValueIter<'a> =
    Box<dyn Iterator<Item = Result<(Position, String)>> + 'a>;

/// Most heights in one call to `ScanStore::scan`. The caller's check runs
/// between calls, so this limits how late a deadline is noticed.
pub const MAX_SCAN_HEIGHTS: u64 = 64;

/// Which events a scan reads. They can live in different records.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum EventsOf {
    Transactions,
    Blocks,
}

/// Streams the query engine needs for EXISTS, CONTAINS, ranges and
/// height-only queries.
///
/// Rules for the iterators here and for `SearchStore::positions`:
/// - An attribute is identified by the joined string `kind.key`. Event types
///   contain dots, so ("a", "b.c") and ("a.b", "c") name the same index.
///   Attributes with an empty kind or key are not indexed.
/// - `heights` is inclusive at both ends. `from > to` yields nothing.
/// - Items come in `Position` order, or in exactly the opposite order when
///   `reverse` is set. A block event (`tx: None`) sorts before the
///   transactions of its block.
/// - Memory stays bounded. `positions` and `tx_positions` never load receipts.
///   `scan` may read values from the stored records, one record at a time.
/// - Heights outside coverage yield nothing. The engine checks coverage.
pub trait ScanStore: SearchStore {
    /// Every indexed `kind.key` attribute of `events` with its value. The engine
    /// asks for at most `MAX_SCAN_HEIGHTS` heights at a time, and for single
    /// heights when an index can name the candidates. Only attributes with
    /// `index: true` appear. An event that repeats the key yields its position
    /// once per value, in any order. `event` is always `Some`.
    fn scan<'a>(
        &'a self,
        events: EventsOf,
        kind: &str,
        key: &str,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<ValueIter<'a>>;

    /// One position per transaction, with `tx: Some` and `event: None`,
    /// including transactions without events.
    fn tx_positions<'a>(
        &'a self,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<PositionIter<'a>>;

    /// How many canonical transactions at these heights have an event with
    /// `kind.key == value`. `None` means that the store has to read every
    /// position to know, and the engine then does that. Run `check` now and
    /// then, and stop with its error.
    ///
    /// The engine reads the page after this. If a new block repeats a
    /// transaction in between, that page can be one item short of the total.
    fn count_txs(
        &self,
        _kind: &str,
        _key: &str,
        _value: &str,
        _heights: (u64, u64),
        _check: &dyn Fn() -> Result<()>,
    ) -> Result<Option<u64>> {
        Ok(None)
    }

    /// Whether the transaction at this position is the one its hash resolves
    /// to in `tx_by_hash`. A hash can be included more than once. The highest
    /// (height, index) wins, whether that transaction succeeded or failed.
    /// Called once per match, so it must not load receipts.
    fn is_canonical(&self, height: u64, index: u32) -> Result<bool>;
}
