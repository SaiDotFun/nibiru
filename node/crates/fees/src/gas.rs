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
        TxGas {
            used: 0,
            limit,
            kind: Kind::Finite,
        }
    }

    /// Counts gas and never fails. `limit` is only what gets reported.
    pub fn unbounded(limit: u64) -> Self {
        TxGas {
            used: 0,
            limit,
            kind: Kind::Unbounded,
        }
    }

    /// Always reports `used`, whatever is consumed.
    pub fn fixed(used: u64) -> Self {
        TxGas {
            used,
            limit: u64::MAX,
            kind: Kind::Fixed,
        }
    }

    /// A finite meter with its whole limit used.
    pub fn spent(limit: u64) -> Self {
        TxGas {
            used: limit,
            limit,
            kind: Kind::Finite,
        }
    }
}

impl GasMeter for TxGas {
    fn consume(&mut self, amount: u64) -> Result<()> {
        if self.kind == Kind::Fixed {
            return Ok(());
        }
        let sum = self.used.checked_add(amount);
        self.used = sum.unwrap_or(u64::MAX);
        if sum.is_none() || (self.kind == Kind::Finite && self.used > self.limit)
        {
            return Err(Error::OutOfGas {
                used: self.used,
                limit: self.limit,
            });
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

struct Prices {
    has: u64,
    delete: u64,
    read: u64,
    read_byte: u64,
    write: u64,
    write_byte: u64,
    iter_next: u64,
}

const PERSISTENT: Prices = Prices {
    has: 1000,
    delete: 1000,
    read: 1000,
    read_byte: 3,
    write: 2000,
    write_byte: 30,
    iter_next: 30,
};

/// For the transient store of `params`. The other transient stores hold
/// collections, whose methods in Go all pay the persistent prices.
const TRANSIENT: Prices = Prices {
    has: 100,
    delete: 100,
    read: 100,
    read_byte: 0,
    write: 200,
    write_byte: 3,
    iter_next: 3,
};

/// The prices and the free prefix length for a state key.
fn prices(state_key: &[u8]) -> Result<(&'static Prices, usize)> {
    let (store, key) = nibiru_node_store::split_store_key(state_key)?;
    let prices = if store == "transient_params" {
        &TRANSIENT
    } else {
        &PERSISTENT
    };
    Ok((prices, state_key.len() - key.len()))
}

/// Charges a meter for each operation as the Go node's `gaskv` store does,
/// with `KVGasConfig` and `TransientGasConfig` prices. Keys are state keys, and
/// the store name in front is free.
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
        GasKv {
            store,
            meter: RefCell::new(meter),
        }
    }

    /// Charges for work other than store operations.
    pub fn consume(&self, amount: u64) -> Result<()> {
        self.meter.borrow_mut().consume(amount)
    }

    pub fn has(&self, key: &[u8]) -> Result<bool> {
        self.consume(prices(key)?.0.has)?;
        Ok(self.store.get(key)?.is_some())
    }

    fn per_byte(
        &self,
        price: u64,
        key_len: usize,
        value_len: usize,
    ) -> Result<()> {
        self.consume(price * key_len as u64)?;
        self.consume(price * value_len as u64)
    }

    /// The price of opening an iterator on `row`, and of moving on from it.
    fn seek(
        &self,
        p: &Prices,
        prefix: usize,
        row: Option<&(Vec<u8>, Vec<u8>)>,
    ) -> Result<()> {
        if let Some((key, value)) = row {
            self.per_byte(p.read_byte, key.len() - prefix, value.len())?;
        }
        self.consume(p.iter_next)
    }
}

impl KvRead for GasKv<'_> {
    fn get(&self, key: &[u8]) -> Result<Option<Vec<u8>>> {
        let (p, prefix) = prices(key)?;
        self.consume(p.read)?;
        let value = self.store.get(key)?;
        self.per_byte(
            p.read_byte,
            key.len() - prefix,
            value.as_ref().map_or(0, Vec::len),
        )?;
        Ok(value)
    }

    /// The first row is paid for when the iterator opens, and every row again
    /// when the iterator leaves it. A range must start inside the store it
    /// reads, because the store decides the price.
    fn range<'a>(
        &'a self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        reverse: bool,
    ) -> Result<RecordIter<'a>> {
        let start = start.ok_or_else(|| {
            Error::Store("metered range without a start".into())
        })?;
        let (p, prefix) = prices(start)?;
        let mut rows = self.store.range(Some(start), end, reverse)?;
        let single = matches!(end, Some([head @ .., 0]) if head == start);
        if single
            && (start.starts_with(b"acc\0") || start.starts_with(b"bank\0"))
        {
            self.consume(p.has)?;
            return Ok(rows);
        }
        let mut row = rows.next().transpose()?;
        self.seek(p, prefix, row.as_ref())?;
        let mut opened = false;
        Ok(Box::new(std::iter::from_fn(move || {
            if std::mem::replace(&mut opened, true) {
                let left = row.take()?;
                let moved = self.seek(p, prefix, Some(&left));
                row = match moved.and_then(|()| rows.next().transpose()) {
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
        let (p, prefix) = prices(key)?;
        self.consume(p.write)?;
        self.per_byte(p.write_byte, key.len() - prefix, value.len())?;
        self.store.set(key, value)
    }

    fn delete(&mut self, key: &[u8]) -> Result<()> {
        self.consume(prices(key)?.0.delete)?;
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
            store: String,
            op: String,
            key: String,
            value: String,
            end: Option<String>,
            reverse: bool,
            take: i64,
            rows: usize,
            gas: u64,
        }
        let ops: Vec<Op> =
            serde_json::from_str(include_str!("../testdata/gas.json")).unwrap();
        let (mut store, mut gas) = (MemStore::default(), TxGas::unbounded(0));
        for (i, op) in ops.iter().enumerate() {
            let state_key =
                |text: &str| store_key(&op.store, &hex::decode(text).unwrap());
            let key = state_key(&op.key);
            let mut kv = GasKv::new(&mut store, &mut gas);
            match op.op.as_str() {
                "set" => kv.set(&key, &hex::decode(&op.value).unwrap()).unwrap(),
                "get" => drop(kv.get(&key).unwrap()),
                "has" => drop(kv.has(&key).unwrap()),
                "delete" => kv.delete(&key).unwrap(),
                "scan" => {
                    // Go's open end stops at the end of the store.
                    let end = match &op.end {
                        Some(end) => state_key(end),
                        None => [op.store.as_bytes(), &[0, 2]].concat(),
                    };
                    let rows =
                        kv.range(Some(&key), Some(&end), op.reverse).unwrap();
                    let take = usize::try_from(op.take).unwrap_or(usize::MAX);
                    assert_eq!(
                        rows.take(take).filter(|r| r.is_ok()).count(),
                        op.rows,
                        "op {i}"
                    );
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
        assert!(
            crate::keys::has(&GasKv::new(&mut store, &mut gas), &key).unwrap()
        );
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
