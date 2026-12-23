use std::collections::BTreeMap;
use std::ops::Bound::{Excluded, Included, Unbounded};

use cosmwasm_std::{Order, Record};
use cosmwasm_vm::{BackendError, BackendResult, GasInfo, Storage};

pub const MULTIPLIER: u64 = 140_000_000;

#[derive(Clone, Copy)]
pub enum StorageMode {
    Bare,
    Fair,
}

pub struct MapStorage {
    entries: BTreeMap<Vec<u8>, Vec<u8>>,
    iterators: Vec<std::vec::IntoIter<Record>>,
    prefix_len: u64,
    mode: StorageMode,
}

impl MapStorage {
    pub fn new(
        entries: BTreeMap<Vec<u8>, Vec<u8>>,
        prefix_len: u64,
        mode: StorageMode,
    ) -> Self {
        Self {
            entries,
            iterators: Vec::new(),
            prefix_len,
            mode,
        }
    }

    pub fn close_iterators(&mut self) {
        self.iterators.clear();
    }

    fn gas(&self, sdk_gas: u64) -> GasInfo {
        match self.mode {
            StorageMode::Bare => GasInfo::free(),
            StorageMode::Fair => {
                GasInfo::with_externally_used(sdk_gas * MULTIPLIER)
            }
        }
    }

    fn seek_cost(&self, record: Option<&Record>) -> u64 {
        30 + record.map_or(0, |(key, value)| {
            3 * (self.prefix_len + (key.len() + value.len()) as u64)
        })
    }
}

impl Storage for MapStorage {
    fn get(&self, key: &[u8]) -> BackendResult<Option<Vec<u8>>> {
        let value = self.entries.get(key).cloned();
        let bytes = self.prefix_len
            + key.len() as u64
            + value.as_ref().map_or(0, Vec::len) as u64;
        (Ok(value), self.gas(1000 + 3 * bytes))
    }

    fn set(&mut self, key: &[u8], value: &[u8]) -> BackendResult<()> {
        self.entries.insert(key.to_vec(), value.to_vec());
        let bytes = self.prefix_len + (key.len() + value.len()) as u64;
        (Ok(()), self.gas(2000 + 30 * bytes))
    }

    fn remove(&mut self, key: &[u8]) -> BackendResult<()> {
        self.entries.remove(key);
        (Ok(()), self.gas(1000))
    }

    fn scan(
        &mut self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        order: Order,
    ) -> BackendResult<u32> {
        let mut records: Vec<Record> = match (start, end) {
            (Some(start), Some(end)) if start >= end => Vec::new(),
            _ => self
                .entries
                .range::<[u8], _>((
                    start.map_or(Unbounded, Included),
                    end.map_or(Unbounded, Excluded),
                ))
                .map(|(key, value)| (key.clone(), value.clone()))
                .collect(),
        };
        if order == Order::Descending {
            records.reverse();
        }
        let gas = self.gas(self.seek_cost(records.first()));
        let id = self.iterators.len() as u32;
        self.iterators.push(records.into_iter());
        (Ok(id), gas)
    }

    fn next(&mut self, iterator_id: u32) -> BackendResult<Option<Record>> {
        let Some(iterator) = self.iterators.get_mut(iterator_id as usize) else {
            return (
                Err(BackendError::iterator_does_not_exist(iterator_id)),
                GasInfo::free(),
            );
        };
        let record = iterator.next();
        // Go charges the current row when opening the iterator and again when
        // advancing from that row. An exhausted callback charges nothing.
        let gas = record
            .as_ref()
            .map_or(GasInfo::free(), |row| self.gas(self.seek_cost(Some(row))));
        (Ok(record), gas)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn iterator_charges_for_current_row_and_respects_bounds() {
        let entries = BTreeMap::from([
            (b"a".to_vec(), b"x".to_vec()),
            (b"b".to_vec(), b"yy".to_vec()),
            (b"c".to_vec(), b"zzz".to_vec()),
        ]);
        let mut store = MapStorage::new(entries, 33, StorageMode::Fair);
        let (id, gas) = store.scan(Some(b"a"), Some(b"c"), Order::Descending);
        let id = id.unwrap();
        assert_eq!(gas.externally_used, 138 * MULTIPLIER);
        assert_eq!(store.next_key(id), (Ok(Some(b"b".to_vec())), gas));
        assert_eq!(
            store.next_value(id),
            (
                Ok(Some(b"x".to_vec())),
                GasInfo::with_externally_used(135 * MULTIPLIER)
            )
        );
        assert_eq!(store.next(id), (Ok(None), GasInfo::free()));
    }

    #[test]
    fn closes_partially_consumed_ranges_without_dropping_storage() {
        let mut store = MapStorage::new(
            BTreeMap::from([
                (b"a".to_vec(), vec![1; 4096]),
                (b"b".to_vec(), vec![2; 4096]),
            ]),
            33,
            StorageMode::Fair,
        );
        let (ascending, _) = store.scan(None, None, Order::Ascending);
        let (descending, _) = store.scan(None, None, Order::Descending);
        let ascending = ascending.unwrap();
        let descending = descending.unwrap();
        assert_eq!(store.next_key(ascending).0.unwrap(), Some(b"a".to_vec()));

        store.close_iterators();

        for id in [ascending, descending] {
            assert_eq!(
                store.next(id).0,
                Err(BackendError::iterator_does_not_exist(id))
            );
        }
        assert_eq!(store.get(b"b").0.unwrap(), Some(vec![2; 4096]));
    }
}
