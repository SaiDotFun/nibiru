//! Query engine for transaction and block search.
//!
//! `Engine` parses a query, streams index positions in chain order through a
//! `ScanStore`, counts every match and loads receipts only for one page.

mod engine;
mod filter;
pub mod mem;
mod plan;
mod scan;
mod stream;
mod syntax;
mod value;

pub use engine::{parse_order, Engine, Page, PageRequest};
pub use filter::{
    matches_attributes, validate_attributes, AttributeFilter, EventGroup,
    TxFilter,
};
pub use scan::{EventsOf, PositionIter, ScanStore, ValueIter, MAX_SCAN_HEIGHTS};
pub use syntax::{parse, Arg, Condition, Op, MAX_QUERY_LENGTH};
pub use value::Timestamp;
