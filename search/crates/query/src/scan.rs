//! Chain-order scans that the frozen `SearchStore` trait does not offer.

use nibiru_search_types::{Position, Result, SearchStore};

pub type PositionIter<'a> = Box<dyn Iterator<Item = Result<Position>> + 'a>;
pub type ValueIter<'a> = Box<dyn Iterator<Item = Result<(Position, String)>> + 'a>;

/// Streams the query engine needs for EXISTS, CONTAINS, ranges and
/// height-only queries.
///
/// Rules for both methods, and for `SearchStore::positions`:
/// - `heights` is inclusive at both ends. `from > to` yields nothing.
/// - Items come in `Position` order, or in exactly the opposite order when
///   `reverse` is set. A block event (`tx: None`) sorts before the
///   transactions of its block.
/// - The iterator holds a bounded number of items and never loads receipts.
/// - Heights outside coverage yield nothing. The engine checks coverage.
pub trait ScanStore: SearchStore {
    /// Every indexed `kind.key` attribute with its value, for transaction and
    /// block events. Only attributes with `index: true` appear. An event that
    /// repeats the key yields its position once per value, in any order.
    /// `event` is always `Some`.
    fn scan<'a>(
        &'a self,
        kind: &str,
        key: &str,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<ValueIter<'a>>;

    /// One position per transaction, with `tx: Some` and `event: None`,
    /// including transactions without events.
    fn tx_positions<'a>(&'a self, heights: (u64, u64), reverse: bool) -> Result<PositionIter<'a>>;
}
