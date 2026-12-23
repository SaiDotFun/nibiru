//! A contract's state in an ordered map, with the Go node's store gas.

use std::collections::BTreeMap;
use std::ops::Bound::{Excluded, Included, Unbounded};

use cosmwasm_vm::{BackendError, BackendResult, GasInfo, Storage};
use nibiru_std::cw::{Order, Record};

/// CosmWasm gas per unit of SDK gas.
pub const MULTIPLIER: u64 = 140_000_000;

pub struct MapStorage {
    entries: BTreeMap<Vec<u8>, Vec<u8>>,
    iterators: Vec<Range>,
    prefix_len: u64,
}

/// The part of a range that an iterator has not returned yet.
struct Range {
    start: Option<Vec<u8>>,
    /// Whether `start` was returned already.
    after_start: bool,
    end: Option<Vec<u8>>,
    order: Order,
}

impl MapStorage {
    pub fn new(entries: BTreeMap<Vec<u8>, Vec<u8>>, prefix_len: u64) -> Self {
        Self {
            entries,
            iterators: Vec::new(),
            prefix_len,
        }
    }

    /// Go charges a row when an iterator reaches it.
    fn seek_gas(&self, row: Option<(&Vec<u8>, &Vec<u8>)>) -> GasInfo {
        gas(30
            + row.map_or(0, |(key, value)| {
                3 * (self.prefix_len + (key.len() + value.len()) as u64)
            }))
    }

    fn peek(&self, range: &Range) -> Option<(&Vec<u8>, &Vec<u8>)> {
        if let (Some(start), Some(end)) = (&range.start, &range.end) {
            if start >= end {
                return None; // BTreeMap::range panics on these bounds
            }
        }
        let start = match range.start.as_deref() {
            Some(key) if range.after_start => Excluded(key),
            Some(key) => Included(key),
            None => Unbounded,
        };
        let end = range.end.as_deref().map_or(Unbounded, Excluded);
        let mut rows = self.entries.range::<[u8], _>((start, end));
        match range.order {
            Order::Ascending => rows.next(),
            Order::Descending => rows.next_back(),
        }
    }
}

fn gas(sdk_gas: u64) -> GasInfo {
    GasInfo::with_externally_used(sdk_gas * MULTIPLIER)
}

impl Storage for MapStorage {
    fn get(&self, key: &[u8]) -> BackendResult<Option<Vec<u8>>> {
        let value = self.entries.get(key).cloned();
        let len = key.len() + value.as_ref().map_or(0, Vec::len);
        (Ok(value), gas(1000 + 3 * (self.prefix_len + len as u64)))
    }

    fn set(&mut self, key: &[u8], value: &[u8]) -> BackendResult<()> {
        self.entries.insert(key.to_vec(), value.to_vec());
        let len = self.prefix_len + (key.len() + value.len()) as u64;
        (Ok(()), gas(2000 + 30 * len))
    }

    fn remove(&mut self, key: &[u8]) -> BackendResult<()> {
        self.entries.remove(key);
        (Ok(()), gas(1000))
    }

    fn scan(
        &mut self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        order: Order,
    ) -> BackendResult<u32> {
        let range = Range {
            start: start.map(<[u8]>::to_vec),
            after_start: false,
            end: end.map(<[u8]>::to_vec),
            order,
        };
        let used = self.seek_gas(self.peek(&range));
        self.iterators.push(range);
        (Ok(self.iterators.len() as u32 - 1), used)
    }

    fn next(&mut self, id: u32) -> BackendResult<Option<Record>> {
        let Some(range) = self.iterators.get(id as usize) else {
            let error = BackendError::iterator_does_not_exist(id);
            return (Err(error), GasInfo::free());
        };
        let Some(row) = self.peek(range) else {
            return (Ok(None), GasInfo::free());
        };
        let used = self.seek_gas(Some(row));
        let record = (row.0.clone(), row.1.clone());
        let range = &mut self.iterators[id as usize];
        match range.order {
            Order::Ascending => {
                range.start = Some(record.0.clone());
                range.after_start = true;
            }
            Order::Descending => range.end = Some(record.0.clone()),
        }
        (Ok(Some(record)), used)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use nibiru_std::cw::Binary;

    fn store() -> MapStorage {
        let rows = [("a", "x"), ("b", "yy"), ("c", "zzz")];
        let rows = rows.map(|(k, v)| (k.into(), v.into()));
        MapStorage::new(BTreeMap::from(rows), 33)
    }

    fn keys(
        store: &mut MapStorage,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        order: Order,
    ) -> String {
        let id = store.scan(start, end, order).0.unwrap();
        std::iter::from_fn(|| store.next(id).0.unwrap())
            .map(|(key, _)| String::from_utf8(key).unwrap())
            .collect()
    }

    #[test]
    fn iterates_both_ways_within_the_bounds() {
        use Order::{Ascending, Descending};
        let store = &mut store();
        assert_eq!(keys(store, None, None, Ascending), "abc");
        assert_eq!(keys(store, None, None, Descending), "cba");
        assert_eq!(keys(store, Some(b"a"), Some(b"c"), Ascending), "ab");
        assert_eq!(keys(store, Some(b"a"), Some(b"c"), Descending), "ba");
        assert_eq!(keys(store, Some(b"aa"), None, Ascending), "bc");
        assert_eq!(keys(store, Some(b"c"), Some(b"a"), Ascending), "");
        assert_eq!(keys(store, Some(b"b"), Some(b"b"), Descending), "");
    }

    #[test]
    fn charges_a_row_on_open_and_again_when_returned() {
        let mut store = store();
        let (id, used) = store.scan(Some(b"a"), Some(b"c"), Order::Descending);
        let id = id.unwrap();
        assert_eq!(used, gas(30 + 3 * (33 + 3)));
        assert_eq!(store.next(id).1, used);
        assert_eq!(store.next(id).1, gas(30 + 3 * (33 + 2)));
        assert_eq!(store.next(id), (Ok(None), GasInfo::free()));
        assert!(store.next(id + 1).0.is_err());
    }

    #[derive(serde::Deserialize)]
    struct Vector {
        seed: i64,
        prefix_len: u64,
        ops: Vec<Op>,
    }

    #[derive(serde::Deserialize)]
    struct Op {
        kind: String,
        a: Option<Binary>,
        b: Option<Binary>,
        #[serde(default)]
        reverse: bool,
        rows: Option<Vec<(Binary, Binary)>>,
        gas: Vec<u64>,
    }

    /// Random operations and their results from the Go node's store stack. See
    /// memstore/vectors_test.go.
    #[test]
    fn matches_go_on_random_operations() {
        let vectors: Vec<Vector> =
            serde_json::from_str(include_str!("../testdata/storage.json"))
                .unwrap();
        assert_eq!(vectors.len(), 20);
        for Vector {
            seed,
            prefix_len,
            ops,
        } in vectors
        {
            let mut store = MapStorage::new(BTreeMap::new(), prefix_len);
            for (i, op) in ops.iter().enumerate() {
                let (a, b) = (op.a.as_deref(), op.b.as_deref());
                let mut used = Vec::new();
                let mut rows = Vec::new();
                match op.kind.as_str() {
                    "set" => used.push(store.set(a.unwrap(), b.unwrap()).1),
                    "remove" => used.push(store.remove(a.unwrap()).1),
                    "get" => {
                        let (value, gas) = store.get(a.unwrap());
                        used.push(gas);
                        let key = a.unwrap().to_vec();
                        rows.extend(value.unwrap().map(|v| (key, v)));
                    }
                    "scan" => {
                        let order = if op.reverse {
                            Order::Descending
                        } else {
                            Order::Ascending
                        };
                        let (id, gas) = store.scan(a, b, order);
                        let id = id.unwrap();
                        used.push(gas);
                        while let (Ok(Some(row)), gas) = store.next(id) {
                            used.push(gas);
                            rows.push(row);
                        }
                    }
                    other => panic!("unknown operation {other}"),
                }
                let want: Vec<Record> = op
                    .rows
                    .iter()
                    .flatten()
                    .map(|(k, v)| (k.to_vec(), v.to_vec()))
                    .collect();
                let gas: Vec<_> = op.gas.iter().map(|g| gas(*g)).collect();
                assert_eq!(rows, want, "seed {seed}, operation {i}");
                assert_eq!(used, gas, "seed {seed}, operation {i}");
            }
        }
    }
}
