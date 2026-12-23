use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::ops::Bound;
use std::panic::{catch_unwind, resume_unwind, AssertUnwindSafe};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError, RwLock, RwLockWriteGuard};
use std::time::{Duration, Instant};

use nibiru_bft::{TxLimits, TxPool, TxPoolGuard};
use nibiru_bft_types::merkle::sha256;
use nibiru_bft_types::proto::abci::{
    CheckTxType, ExecTxResult, RequestCheckTx, ResponseCheckTx,
};
use nibiru_bft_types::Bytes;
use nibiru_node_abci::Application;
use tokio::sync::watch;

use crate::seen::{Key, Seen};

/// The `[mempool]` settings of `config.toml`.
#[derive(Clone, Debug)]
pub struct Config {
    /// Check what is left again after each block.
    pub recheck: bool,
    /// After this long, the rest stays without another check.
    pub recheck_timeout: Duration,
    /// Send transactions to peers.
    pub broadcast: bool,
    /// Send to at most this many persistent peers at a time. 0 is no limit, and
    /// unconditional peers do not count.
    pub max_gossip_persistent: usize,
    /// The same for all other peers.
    pub max_gossip_others: usize,
    /// Transactions in the pool.
    pub size: usize,
    /// Bytes of all transactions in the pool.
    pub max_txs_bytes: usize,
    /// Transactions to remember, also after they left the pool.
    pub cache_size: usize,
    /// Never check a refused transaction again while it is remembered.
    pub keep_invalid_txs_in_cache: bool,
    pub max_tx_bytes: usize,
}

impl Default for Config {
    fn default() -> Self {
        Self {
            recheck: true,
            recheck_timeout: Duration::from_secs(1),
            broadcast: true,
            max_gossip_persistent: 0,
            max_gossip_others: 0,
            size: 5_000,
            max_txs_bytes: 1 << 30,
            cache_size: 10_000,
            keep_invalid_txs_in_cache: false,
            max_tx_bytes: 1 << 20,
        }
    }
}

/// Why the pool did not take a transaction. If the application refused it,
/// [`Pool::check_tx`] returns its answer instead.
#[derive(Debug, thiserror::Error)]
pub enum Rejected {
    #[error("mempool is full: {txs} transactions, {bytes} bytes")]
    Full { txs: usize, bytes: usize },
    #[error("transaction has {size} bytes, more than {max}")]
    TooLarge { size: i64, max: i64 },
    #[error("transaction was seen before")]
    Seen,
    #[error("transaction wants {wanted} gas, a block has {max}")]
    Gas { wanted: i64, max: i64 },
    #[error("application: {0}")]
    App(#[from] nibiru_node_types::Error),
}

/// Transactions that passed `CheckTx`, in order of arrival.
pub struct Pool {
    app: Arc<dyn Application>,
    config: Config,
    /// Read during `CheckTx`. Written while a block changes the state that
    /// `CheckTx` reads.
    gate: RwLock<()>,
    /// Never held during a call to the application.
    inner: Mutex<Inner>,
    /// The number of the newest transaction.
    newest: watch::Sender<u64>,
    failed: AtomicU64,
    /// Why the application can check no more transactions.
    app_error: watch::Sender<Option<String>>,
}

struct Inner {
    /// By number. Numbers start at 1 and are not used again.
    txs: BTreeMap<u64, Entry>,
    numbers: HashMap<Key, u64>,
    bytes: usize,
    next: u64,
    seen: Seen,
    height: i64,
    limits: TxLimits,
}

struct Entry {
    tx: Bytes,
    key: Key,
    gas_wanted: i64,
    /// The last block when it was checked.
    height: i64,
    /// Connections whose peer has it, because it came from there.
    senders: BTreeSet<u64>,
}

/// A transaction to send to one peer.
pub(crate) struct Outgoing {
    pub number: u64,
    pub tx: Bytes,
    pub height: i64,
    pub peer_has_it: bool,
}

impl Pool {
    /// `height` is the last block. `limits` come from its state.
    pub fn new(
        app: Arc<dyn Application>,
        config: Config,
        height: i64,
        limits: TxLimits,
    ) -> Self {
        let inner = Inner {
            txs: BTreeMap::new(),
            numbers: HashMap::new(),
            bytes: 0,
            next: 1,
            seen: Seen::new(config.cache_size),
            height,
            limits,
        };
        Self {
            app,
            config,
            gate: RwLock::new(()),
            inner: Mutex::new(inner),
            newest: watch::Sender::new(0),
            failed: AtomicU64::new(0),
            app_error: watch::Sender::new(None),
        }
    }

    /// Asks the application about a transaction, and adds it if the answer has
    /// code 0. `from` is the number of the connection it came from, which must
    /// not be used again. Blocks, also while a block is applied.
    ///
    /// If the application fails or panics, [`gossip`](crate::gossip) ends with its error.
    pub fn check_tx(
        &self,
        tx: Bytes,
        from: Option<u64>,
    ) -> Result<ResponseCheckTx, Rejected> {
        let _gate = self.gate.read().unwrap_or_else(PoisonError::into_inner);
        let key = sha256(&tx);
        {
            let mut inner = self.inner();
            inner.check_room(&self.config, tx.len())?;
            let max = self.config.max_tx_bytes;
            if tx.len() > max {
                let (size, max) = (tx.len() as i64, max as i64);
                return Err(Rejected::TooLarge { size, max });
            }
            check_size(&tx, inner.limits)?;
            if !inner.seen.insert(key) {
                inner.add_sender(&key, from);
                return Err(Rejected::Seen);
            }
        }

        let check = || self.app.check_tx(request(&tx, CheckTxType::New));
        let answer = catch_unwind(AssertUnwindSafe(check));
        let answer = answer.unwrap_or_else(|panic| {
            self.app_error.send_replace(Some("it panicked".into()));
            resume_unwind(panic)
        });

        let mut inner = self.inner();
        let response = answer.inspect_err(|err| {
            inner.seen.remove(&key);
            self.app_error.send_replace(Some(err.to_string()));
        })?;
        if response.code != 0 {
            self.failed.fetch_add(1, Ordering::Relaxed);
            inner.forget_invalid(&self.config, &key);
            return Ok(response);
        }
        check_gas(response.gas_wanted, inner.limits).inspect_err(|_| {
            self.failed.fetch_add(1, Ordering::Relaxed);
            inner.forget_invalid(&self.config, &key);
        })?;
        // Others may have come in since the first look.
        inner
            .check_room(&self.config, tx.len())
            .inspect_err(|_| inner.seen.remove(&key))?;
        if inner.numbers.contains_key(&key) {
            // It was still here after the cache had forgotten it.
            inner.add_sender(&key, from);
            return Ok(response);
        }
        let number = inner.insert(tx, key, response.gas_wanted, from);
        self.newest.send_replace(number);
        Ok(response)
    }

    /// The number of transactions, and their size in bytes.
    pub fn size(&self) -> (usize, usize) {
        let inner = self.inner();
        (inner.txs.len(), inner.bytes)
    }

    /// How many new transactions were invalid so far: refused by the
    /// application, or wanting more gas than a block has.
    pub fn failed(&self) -> u64 {
        self.failed.load(Ordering::Relaxed)
    }

    /// Resolves when the application has failed to check a transaction.
    pub(crate) async fn app_error(&self) -> String {
        let mut error = self.app_error.subscribe();
        let error = error.wait_for(Option::is_some).await;
        let error = error.expect("the pool has the sender");
        error.clone().unwrap_or_default()
    }

    /// Resolves when the pool has a transaction. Consensus waits for this at
    /// each height if it should not make empty blocks.
    pub async fn not_empty(&self) {
        let mut newest = self.newest.subscribe();
        while self.size().0 == 0 {
            // Fails only without a sender, and `self` is one.
            let _ = newest.changed().await;
        }
    }

    pub(crate) fn config(&self) -> &Config {
        &self.config
    }

    pub(crate) fn subscribe(&self) -> watch::Receiver<u64> {
        self.newest.subscribe()
    }

    /// The first transaction after `number`.
    pub(crate) fn after(
        &self,
        number: u64,
        connection: u64,
    ) -> Option<Outgoing> {
        let inner = self.inner();
        let later = (Bound::Excluded(number), Bound::Unbounded);
        let (number, entry) = inner.txs.range(later).next()?;
        Some(Outgoing {
            number: *number,
            tx: entry.tx.clone(),
            height: entry.height,
            peer_has_it: entry.senders.contains(&connection),
        })
    }

    /// The connection ended. This only frees memory.
    pub(crate) fn forget(&self, connection: u64) {
        for entry in self.inner().txs.values_mut() {
            entry.senders.remove(&connection);
        }
    }

    fn inner(&self) -> MutexGuard<'_, Inner> {
        self.inner.lock().unwrap_or_else(PoisonError::into_inner)
    }
}

impl Inner {
    fn check_room(&self, config: &Config, size: usize) -> Result<(), Rejected> {
        let (txs, bytes) = (self.txs.len(), self.bytes);
        if txs >= config.size || size > config.max_txs_bytes - bytes {
            return Err(Rejected::Full { txs, bytes });
        }
        Ok(())
    }

    fn insert(
        &mut self,
        tx: Bytes,
        key: Key,
        gas_wanted: i64,
        from: Option<u64>,
    ) -> u64 {
        let number = self.next;
        self.next += 1;
        self.bytes += tx.len();
        self.numbers.insert(key, number);
        let entry = Entry {
            // `tx` may be a slice that keeps a much larger message alive.
            tx: Bytes::copy_from_slice(&tx),
            key,
            gas_wanted,
            height: self.height,
            senders: from.into_iter().collect(),
        };
        self.txs.insert(number, entry);
        number
    }

    fn remove(&mut self, key: &Key) {
        let number = self.numbers.remove(key);
        if let Some(entry) = number.and_then(|n| self.txs.remove(&n)) {
            self.bytes -= entry.tx.len();
        }
    }

    fn add_sender(&mut self, key: &Key, from: Option<u64>) {
        let entry = self.numbers.get(key).and_then(|n| self.txs.get_mut(n));
        if let Some(entry) = entry {
            entry.senders.extend(from);
        }
    }

    /// Lets a refused transaction be checked again, unless configured not to.
    fn forget_invalid(&mut self, config: &Config, key: &Key) {
        if !config.keep_invalid_txs_in_cache {
            self.seen.remove(key);
        }
    }
}

impl TxPool for Pool {
    fn lock(&self) -> Box<dyn TxPoolGuard + '_> {
        let gate = self.gate.write().unwrap_or_else(PoisonError::into_inner);
        Box::new(Guard {
            pool: self,
            _gate: gate,
        })
    }

    fn reap(&self, max_bytes: i64, max_gas: i64) -> Vec<Bytes> {
        let _gate = self.gate.read().unwrap_or_else(PoisonError::into_inner);
        let inner = self.inner();
        let (mut bytes, mut gas) = (0, 0_i64);
        let fits = |entry: &&Entry| {
            bytes += encoded_size(&entry.tx);
            gas = gas.saturating_add(entry.gas_wanted);
            (max_bytes < 0 || bytes <= max_bytes)
                && (max_gas < 0 || gas <= max_gas)
        };
        let txs = inner.txs.values().take_while(fits);
        txs.map(|entry| entry.tx.clone()).collect()
    }
}

struct Guard<'a> {
    pool: &'a Pool,
    _gate: RwLockWriteGuard<'a, ()>,
}

impl TxPoolGuard for Guard<'_> {
    fn update(
        &mut self,
        height: i64,
        txs: &[Bytes],
        results: &[ExecTxResult],
        limits: TxLimits,
    ) -> nibiru_bft::Result<()> {
        let Pool { app, config, .. } = self.pool;
        if txs.len() != results.len() {
            let (txs, results) = (txs.len(), results.len());
            return Err(format!("{results} results for {txs} txs").into());
        }
        let left: Vec<(Key, Bytes)> = {
            let mut inner = self.pool.inner();
            inner.height = height;
            inner.limits = limits;
            for (tx, result) in txs.iter().zip(results) {
                let key = sha256(tx);
                if result.code == 0 {
                    inner.seen.insert(key);
                } else {
                    inner.forget_invalid(config, &key);
                }
                inner.remove(&key);
            }
            let left = inner.txs.values();
            left.map(|entry| (entry.key, entry.tx.clone())).collect()
        };
        if !config.recheck {
            return Ok(());
        }
        let started = Instant::now();
        for (n, (key, tx)) in left.iter().enumerate() {
            if started.elapsed() >= config.recheck_timeout {
                let unchecked = left.len() - n;
                tracing::warn!(height, unchecked, "no time to recheck all txs");
                break;
            }
            let response = app.check_tx(request(tx, CheckTxType::Recheck))?;
            let valid = response.code == 0
                && check_size(tx, limits).is_ok()
                && check_gas(response.gas_wanted, limits).is_ok();
            if !valid {
                let mut inner = self.pool.inner();
                inner.remove(key);
                inner.forget_invalid(config, key);
            }
        }
        Ok(())
    }
}

fn request(tx: &Bytes, kind: CheckTxType) -> RequestCheckTx {
    RequestCheckTx {
        tx: tx.clone(),
        r#type: kind.into(),
    }
}

fn check_size(tx: &Bytes, limits: TxLimits) -> Result<(), Rejected> {
    let (size, max) = (encoded_size(tx), limits.max_bytes);
    if size > max {
        return Err(Rejected::TooLarge { size, max });
    }
    Ok(())
}

fn check_gas(wanted: i64, limits: TxLimits) -> Result<(), Rejected> {
    let max = limits.max_gas;
    if max != -1 && !(0..=max).contains(&wanted) {
        return Err(Rejected::Gas { wanted, max });
    }
    Ok(())
}

/// The size that a transaction adds to a block.
fn encoded_size(tx: &Bytes) -> i64 {
    (1 + prost::length_delimiter_len(tx.len()) + tx.len()) as i64
}
