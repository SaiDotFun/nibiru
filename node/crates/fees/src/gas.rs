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
/// `KvRead` has no `has`, so a range over exactly one key counts as one.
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

    fn range<'a>(
        &'a self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        reverse: bool,
    ) -> Result<RecordIter<'a>> {
        let records = self.store.range(start, end, reverse)?;
        if let (Some(start), Some([head @ .., 0])) = (start, end) {
            if head == start {
                self.consume(HAS)?;
                return Ok(records);
            }
        }
        Ok(Box::new(records.map(move |record| {
            let (key, value) = record?;
            self.per_byte(READ_BYTE, &key, &value)?;
            self.consume(ITER_NEXT)?;
            Ok((key, value))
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

    #[test]
    fn store_operations_cost_what_gaskv_charges() {
        let (mut store, mut gas) = (MemStore::default(), TxGas::finite(100_000));
        let key = store_key("bank", b"key");
        let mut expect = 0;
        let mut step = |cost: u64, op: &dyn Fn(&mut GasKv)| {
            op(&mut GasKv::new(&mut store, &mut gas));
            expect += cost;
            assert_eq!(gas.used(), expect);
        };
        step(1000 + 3 * 3, &|kv| assert_eq!(kv.get(&key).unwrap(), None));
        step(2000 + 30 * (3 + 5), &|kv| kv.set(&key, b"value").unwrap());
        step(1000 + 3 * (3 + 5), &|kv| assert!(kv.get(&key).unwrap().is_some()));
        step(1000, &|kv| assert!(crate::keys::has(kv, &key).unwrap()));
        step(30 + 3 * (3 + 5), &|kv| {
            assert_eq!(kv.range(Some(&store_key("bank", b"")), None, false).unwrap().count(), 1)
        });
        step(1000, &|kv| kv.delete(&key).unwrap());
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
