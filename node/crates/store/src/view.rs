use std::ops::Bound;

use nibiru_node_types::{Error, KvRead, RecordIter, Result};
use redb::{AccessGuard, ReadOnlyTable, ReadableTable, StorageError};

use crate::key::{self, decode_prior, history_bound, history_prefix, live_key};
use crate::overlay::Merge;

pub(crate) type Bytes = &'static [u8];

pub(crate) fn db_err(e: impl std::fmt::Display) -> Error {
    Error::Store(e.to_string())
}

/// The state after one height's block, pinned: later commits and pruning do
/// not affect it. Holding a view keeps the pages it reads from being reused.
pub struct View {
    pub(crate) table: ReadOnlyTable<Bytes, Bytes>,
    pub(crate) height: u64,
    /// Whether `height` was the committed tip, so live records are the state.
    pub(crate) at_tip: bool,
}

impl View {
    pub fn height(&self) -> u64 {
        self.height
    }

    /// The state before the first change after this height, or `None` if the
    /// key has not changed since.
    fn prior(&self, prefix: &[u8]) -> Result<Option<Option<Vec<u8>>>> {
        let from = [prefix, &(self.height + 1).to_be_bytes()].concat();
        let to = [prefix, &u64::MAX.to_be_bytes()].concat();
        let mut changes =
            self.table.range(&from[..]..=&to[..]).map_err(db_err)?;
        match changes.next() {
            Some(change) => {
                Ok(Some(decode_prior(change.map_err(db_err)?.1.value())?))
            }
            None => Ok(None),
        }
    }

    fn live_range(
        &self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        reverse: bool,
    ) -> Result<RecordIter<'_>> {
        type Entry<'a> = (AccessGuard<'a, Bytes>, AccessGuard<'a, Bytes>);
        fn decode(
            r: std::result::Result<Entry, StorageError>,
        ) -> Result<(Vec<u8>, Vec<u8>)> {
            let (k, v) = r.map_err(db_err)?;
            Ok((k.value()[1..].to_vec(), v.value().to_vec()))
        }
        let lo = live_key(start.unwrap_or_default());
        let hi = end.map_or(vec![key::LIVE + 1], live_key);
        let records = self.table.range(&lo[..]..&hi[..]).map_err(db_err)?;
        Ok(if reverse {
            Box::new(records.rev().map(decode))
        } else {
            Box::new(records.map(decode))
        })
    }
}

impl KvRead for View {
    fn get(&self, key: &[u8]) -> Result<Option<Vec<u8>>> {
        // A key without a store name was never written, so the live lookup
        // below answers for it.
        if let (false, Ok(prefix)) = (self.at_tip, history_prefix(key)) {
            if let Some(prior) = self.prior(&prefix)? {
                return Ok(prior);
            }
        }
        let value = self.table.get(&live_key(key)[..]).map_err(db_err)?;
        Ok(value.map(|v| v.value().to_vec()))
    }

    fn range<'a>(
        &'a self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        reverse: bool,
    ) -> Result<RecordIter<'a>> {
        if matches!((start, end), (Some(s), Some(e)) if s >= e) {
            return Ok(Box::new(std::iter::empty()));
        }
        let live = self.live_range(start, end, reverse)?;
        if self.at_tip {
            return Ok(live);
        }
        let changed = ChangedSince {
            view: self,
            lo: Bound::Included(history_bound(start.unwrap_or_default())),
            hi: Bound::Excluded(
                end.map_or(vec![key::HISTORY + 1], history_bound),
            ),
            reverse,
        };
        Ok(Box::new(Merge::new(changed, live, reverse)))
    }
}

/// Walks the keys that changed after a view's height, with their state at that
/// height. It seeks past the other versions of a key, so a key that changes in
/// every block costs the same as one that changed once.
struct ChangedSince<'a> {
    view: &'a View,
    lo: Bound<Vec<u8>>,
    hi: Bound<Vec<u8>>,
    reverse: bool,
}

type Changed = (Vec<u8>, Option<Vec<u8>>);

impl ChangedSince<'_> {
    fn step(&mut self) -> Result<Option<Changed>> {
        loop {
            let bounds = (
                self.lo.as_ref().map(Vec::as_slice),
                self.hi.as_ref().map(Vec::as_slice),
            );
            let mut entries = self.view.table.range(bounds).map_err(db_err)?;
            let edge = if self.reverse {
                entries.next_back()
            } else {
                entries.next()
            };
            let Some(entry) = edge else { return Ok(None) };
            let entry = entry.map_err(db_err)?;
            let physical = entry.0.value();
            let (state_key, height) = key::split_history_key(physical)?;
            let prefix = &physical[..physical.len() - 8];

            if self.reverse {
                self.hi = Bound::Excluded(prefix.to_vec());
            } else {
                let last = [prefix, &u64::MAX.to_be_bytes()].concat();
                self.lo = Bound::Excluded(last);
            }
            // Going forward, the first entry is often the answer already.
            let prior = if !self.reverse && height > self.view.height {
                Some(decode_prior(entry.1.value())?)
            } else {
                self.view.prior(prefix)?
            };
            if let Some(prior) = prior {
                return Ok(Some((state_key, prior)));
            }
        }
    }
}

impl Iterator for ChangedSince<'_> {
    type Item = Result<Changed>;

    fn next(&mut self) -> Option<Self::Item> {
        self.step().transpose()
    }
}
