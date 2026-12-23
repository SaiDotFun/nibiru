//! Gas for transactions and for the store operations they make.

use std::cell::RefCell;

use nibiru_node_types::{Error, GasMeter, KvRead, KvWrite, RecordIter, Result};

/// The meter of one transaction. Like Go's, it keeps counting the operation
/// that crossed the limit, so `used` can exceed `limit`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct TxGas {
    used: u64,
    limit: u64,
    kind: Kind,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Kind {
    Finite,
    Unbounded,
    Fixed,
}

impl TxGas {
    pub fn finite(limit: u64) -> Self {
        TxGas { used: 0, limit, kind: Kind::Finite }
    }

    /// Counts gas and never fails. `limit` is only what gets reported.
    pub fn unbounded(limit: u64) -> Self {
        TxGas { used: 0, limit, kind: Kind::Unbounded }
    }

    /// Always reports `used`, whatever is consumed.
    pub fn fixed(used: u64) -> Self {
        TxGas { used, limit: u64::MAX, kind: Kind::Fixed }
    }

    /// A finite meter with its whole limit used.
    pub fn spent(limit: u64) -> Self {
        TxGas { used: limit, limit, kind: Kind::Finite }
    }
}

impl GasMeter for TxGas {
    fn consume(&mut self, amount: u64) -> Result<()> {
        if self.kind == Kind::Fixed {
            return Ok(());
        }
        let sum = self.used.checked_add(amount);
        self.used = sum.unwrap_or(u64::MAX);
        if sum.is_none() || (self.kind == Kind::Finite && self.used > self.limit) {
            return Err(Error::OutOfGas { used: self.used, limit: self.limit });
        }
        Ok(())
    }

    fn used(&self) -> u64 {
        self.used
    }

    fn limit(&self) -> u64 {
        self.limit
    }
}

const HAS: u64 = 1000;
const DELETE: u64 = 1000;
const READ: u64 = 1000;
const READ_BYTE: u64 = 3;
const WRITE: u64 = 2000;
const WRITE_BYTE: u64 = 30;
const ITER_NEXT: u64 = 30;

/// Charges a meter for each operation as the Go node's `gaskv` store does,
/// with `KVGasConfig` prices. Keys are state keys, and the store name in front
/// is free.
///
/// `KvRead` has no `has`, and code that only holds a `dyn KvRead` needs one. So
/// in `acc` and `bank`, a range over exactly one key counts as `Has`. The Go
/// node never iterates like that there, and contracts, which might, keep their
/// records in `wasm`. Remove this once the trait has the method.
pub struct GasKv<'a> {
    store: &'a mut dyn KvWrite,
    meter: RefCell<&'a mut dyn GasMeter>,
}

impl<'a> GasKv<'a> {
    pub fn new(store: &'a mut dyn KvWrite, meter: &'a mut dyn GasMeter) -> Self {
        GasKv { store, meter: RefCell::new(meter) }
    }

    /// Charges for work other than store operations.
    pub fn consume(&self, amount: u64) -> Result<()> {
        self.meter.borrow_mut().consume(amount)
    }

    pub fn has(&self, key: &[u8]) -> Result<bool> {
        self.consume(HAS)?;
        Ok(self.store.get(key)?.is_some())
    }

    /// The price of opening an iterator on `row`, and of moving on from it.
    fn seek(&self, row: Option<&(Vec<u8>, Vec<u8>)>) -> Result<()> {
        if let Some((key, value)) = row {
            self.per_byte(READ_BYTE, key, value)?;
        }
        self.consume(ITER_NEXT)
    }

    fn per_byte(&self, price: u64, state_key: &[u8], value: &[u8]) -> Result<()> {
        let (_, key) = nibiru_node_store::split_store_key(state_key)?;
        self.consume(price * key.len() as u64)?;
        self.consume(price * value.len() as u64)
    }
}

impl KvRead for GasKv<'_> {
    fn get(&self, key: &[u8]) -> Result<Option<Vec<u8>>> {
        self.consume(READ)?;
        let value = self.store.get(key)?;
        self.per_byte(READ_BYTE, key, value.as_deref().unwrap_or_default())?;
        Ok(value)
    }

    /// The first row is paid for when the iterator opens, and every row again
    /// when the iterator leaves it.
    fn range<'a>(
        &'a self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        reverse: bool,
    ) -> Result<RecordIter<'a>> {
        let mut rows = self.store.range(start, end, reverse)?;
        if let (Some(start), Some([head @ .., 0])) = (start, end) {
            let (store, _) = nibiru_node_store::split_store_key(start)?;
            if head == start && (store == "acc" || store == "bank") {
                self.consume(HAS)?;
                return Ok(rows);
            }
        }
        let mut row = rows.next().transpose()?;
        self.seek(row.as_ref())?;
        let mut opened = false;
        Ok(Box::new(std::iter::from_fn(move || {
            if std::mem::replace(&mut opened, true) {
                let left = row.take()?;
                row = match self.seek(Some(&left)).and_then(|()| rows.next().transpose()) {
                    Ok(row) => row,
                    Err(e) => return Some(Err(e)),
                };
            }
            row.clone().map(Ok)
        })))
    }
}

impl KvWrite for GasKv<'_> {
    fn set(&mut self, key: &[u8], value: &[u8]) -> Result<()> {
        self.consume(WRITE)?;
        self.per_byte(WRITE_BYTE, key, value)?;
        self.store.set(key, value)
    }

    fn delete(&mut self, key: &[u8]) -> Result<()> {
        self.consume(DELETE)?;
        self.store.delete(key)
    }
}

#[cfg(test)]
mod tests {
    use nibiru_node_store::store_key;
    use nibiru_node_types::MemStore;

    use super::*;

    /// Replays `testdata/gas.json`, which the Go `gaskv` store produced.
    #[test]
    fn matches_the_go_gaskv_store() {
        #[derive(serde::Deserialize)]
        struct Op {
            op: String,
            key: String,
            value: String,
            end: Option<String>,
            reverse: bool,
            take: i64,
            rows: usize,
            gas: u64,
        }
        let ops: Vec<Op> = serde_json::from_str(include_str!("../testdata/gas.json")).unwrap();
        let (mut store, mut gas) = (MemStore::default(), TxGas::unbounded(0));
        for (i, op) in ops.iter().enumerate() {
            let state_key = |text: &str| store_key("wasm", &hex::decode(text).unwrap());
            let key = state_key(&op.key);
            let mut kv = GasKv::new(&mut store, &mut gas);
            match op.op.as_str() {
                "set" => kv.set(&key, &hex::decode(&op.value).unwrap()).unwrap(),
                "get" => drop(kv.get(&key).unwrap()),
                "has" => drop(kv.has(&key).unwrap()),
                "delete" => kv.delete(&key).unwrap(),
                "scan" => {
                    let end = op.end.as_deref().map(state_key);
                    let rows = kv.range(Some(&key), end.as_deref(), op.reverse).unwrap();
                    let take = usize::try_from(op.take).unwrap_or(usize::MAX);
                    assert_eq!(rows.take(take).map(|r| r.unwrap()).count(), op.rows, "op {i}");
                }
                op => panic!("{op}"),
            }
            assert_eq!(gas.used(), op.gas, "op {i} {}", op.op);
        }
    }

    #[test]
    fn existence_checks_through_the_trait_cost_the_same() {
        let (mut store, mut gas) = (MemStore::default(), TxGas::finite(10_000));
        let key = store_key("bank", b"key");
        store.set(&key, b"value").unwrap();
        assert!(crate::keys::has(&GasKv::new(&mut store, &mut gas), &key).unwrap());
        assert_eq!(gas.used(), 1000);
    }

    #[test]
    fn meters_stop_at_the_limit_and_keep_the_overrun() {
        let mut finite = TxGas::finite(10);
        finite.consume(10).unwrap();
        assert!(finite.consume(5).is_err());
        assert_eq!((finite.used(), finite.limit()), (15, 10));
        let mut unbounded = TxGas::unbounded(7);
        unbounded.consume(8).unwrap();
        assert!(unbounded.consume(u64::MAX).is_err());
        let mut fixed = TxGas::fixed(0);
        fixed.consume(u64::MAX).unwrap();
        assert_eq!(fixed.used(), 0);
    }
}
