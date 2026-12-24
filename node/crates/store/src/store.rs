use std::collections::{BTreeMap, BTreeSet};
use std::io::Read;
use std::path::Path;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, RwLock};
use std::thread::{self, JoinHandle};

use nibiru_node_commitment::{app_hash, Builder, Change, Summary};
use nibiru_node_types::{Batch, Error, KvRead, Result, StateStore};
use prost::Message;
use redb::{
    Database, Durability, ReadableDatabase, ReadableTable, TableDefinition,
    WriteTransaction,
};

use crate::key::{
    self, changed_key, commit_key, decode_height, encode_prior, history_prefix,
    live_key, meta_key, split_store_key, store_key, summary_key,
};
use crate::snapshot::{invalid, ItemReader};
use crate::view::{db_err, Bytes, View};

/// One table holds every record under the physical keys of the Go flat store.
const TABLE: TableDefinition<Bytes, Bytes> = TableDefinition::new("flat");

const LATEST: &str = "commit/latest";
/// Written once: the first committed height, which has nothing before it.
const OLDEST: &str = "backfill/oldest";
/// Written by the pruner, and only rises.
const CUTOFF: &str = "prune/cutoff";

/// Stores with this name prefix last for one block. They are never written to
/// disk and have no part in the app hash.
const TRANSIENT: &str = "transient_";

type Summaries = BTreeMap<String, Summary>;

/// Durable state on redb: live records, one reverse delta per changed key and
/// block, and one LtHash summary per store.
pub struct FlatStore {
    db: Arc<Database>,
    /// Height and app hash of the last block that `commit` returned for.
    head: RwLock<(u64, [u8; 32])>,
    /// The last height on disk, which is `head` or the height before it.
    synced: Arc<AtomicU64>,
    /// Whether `commit` returns before its block is on disk.
    background: bool,
    /// Held by `commit` from the wait for the last sync to the start of its own.
    syncing: Mutex<Syncing>,
    /// Summaries at `head`. Held for the whole of a commit.
    summaries: Mutex<Summaries>,
    /// The stores of the next commit. They differ from those in `summaries`
    /// only between [`FlatStore::open_upgraded`] and that commit.
    mounted: BTreeSet<String>,
}

/// The sync that runs behind the last commit.
#[derive(Default)]
struct Syncing {
    running: Option<JoinHandle<Result<()>>>,
    /// Why a sync failed. No block can be committed after that.
    failed: Option<String>,
}

impl Syncing {
    fn wait(&mut self) -> Result<()> {
        if let Some(sync) = self.running.take() {
            let panicked = |_| Err(Error::Store("the sync panicked".into()));
            if let Err(e) = sync.join().unwrap_or_else(panicked) {
                self.failed = Some(e.to_string());
            }
        }
        match &self.failed {
            Some(e) => Err(Error::Store(format!("a block is not on disk: {e}"))),
            None => Ok(()),
        }
    }
}

/// A crash must not lose the block that a finished sync covered, so the store
/// waits for one before the database closes.
impl Drop for FlatStore {
    fn drop(&mut self) {
        if let Ok(syncing) = self.syncing.get_mut() {
            let _ = syncing.wait();
        }
    }
}

impl FlatStore {
    /// Makes `commit` return once its block can be read, and syncs the block on
    /// a thread behind it. The next `commit` waits for that sync, so a crash
    /// loses one block at most, which consensus must run again:
    ///
    /// - ABCI `Info` reports [`FlatStore::head`].
    /// - `retain_height` is at most [`FlatStore::synced_height`].
    /// - [`FlatStore::sync`] comes before an upgrade or halt stops the node, and
    ///   before a snapshot.
    pub fn with_background_sync(mut self) -> Self {
        self.background = true;
        self
    }

    /// Height and app hash of the last block that `commit` returned for.
    pub fn head(&self) -> (u64, [u8; 32]) {
        *self.head.read().unwrap()
    }

    /// The last height that a crash cannot lose.
    pub fn synced_height(&self) -> u64 {
        self.synced.load(Ordering::Acquire)
    }

    /// Returns once `head` is on disk. After a failed sync this and `commit`
    /// return the error every time, and the node must stop.
    pub fn sync(&self) -> Result<()> {
        self.syncing.lock().unwrap().wait()
    }

    /// Opens or creates the store. `stores` names every mounted store, because
    /// the app hash covers empty ones too. It must match what the database was
    /// last committed with.
    pub fn open(path: impl AsRef<Path>, stores: &[&str]) -> Result<Self> {
        Self::from_db(Database::create(path).map_err(db_err)?, stores)
    }

    /// Opens the store for a binary that adds or removes stores at height
    /// `upgrade`, and may do so at every later start. The commit of that height
    /// creates the added stores empty and deletes every record of the removed
    /// ones, whose history stays readable.
    ///
    /// Fails if the block before `upgrade` is missing. The new binary must not
    /// run it, because the old one may give another result.
    pub fn open_upgraded(
        path: impl AsRef<Path>,
        stores: &[&str],
        upgrade: u64,
    ) -> Result<Self> {
        let db = Database::create(path).map_err(db_err)?;
        Self::upgrade_db(db, stores, upgrade)
    }

    pub(crate) fn upgrade_db(
        db: Database,
        stores: &[&str],
        upgrade: u64,
    ) -> Result<Self> {
        let txn = db.begin_read().map_err(db_err)?;
        let table = txn.open_table(TABLE).map_err(db_err)?;
        let height = read_height(&table, LATEST)?.unwrap_or(0);
        if height == 0 || height + 1 < upgrade {
            return Err(Error::Invalid(format!(
                "the upgrade at height {upgrade} needs the block before it, but \
                 the store is at {height}: start the old version first"
            )));
        }
        if height >= upgrade {
            drop((table, txn));
            return Self::from_db(db, stores);
        }
        let committed = read_commit_info(&table, height)?.store_infos;
        drop((table, txn));
        let committed: Vec<&str> =
            committed.iter().map(|s| &s.name[..]).collect();
        let mut store = Self::from_db(db, &committed)?;
        store.mounted = store_names(stores)?;
        Ok(store)
    }

    pub(crate) fn from_db(db: Database, stores: &[&str]) -> Result<Self> {
        let mounted = store_names(stores)?;
        let mut summaries: Summaries = mounted
            .iter()
            .map(|s| (s.clone(), Summary::default()))
            .collect();

        let txn = begin_synced(&db)?;
        let height = {
            let table = txn.open_table(TABLE).map_err(db_err)?;
            let height = read_height(&table, LATEST)?;
            if let Some(height) = height {
                load_summaries(&table, height, &mut summaries)?;
            }
            height.unwrap_or(0)
        };
        txn.commit().map_err(db_err)?;

        let hash = app_hash(&checksums(&summaries));
        Ok(Self {
            db: Arc::new(db),
            head: RwLock::new((height, hash)),
            synced: Arc::new(AtomicU64::new(height)),
            background: false,
            syncing: Mutex::default(),
            summaries: Mutex::new(summaries),
            mounted,
        })
    }

    /// The oldest height [`StateStore::at`] can serve.
    pub fn oldest(&self) -> Result<u64> {
        oldest(&self.latest()?.table)
    }

    /// Drops history that only heights below `cutoff` need, removing at most
    /// `limit` changes and as many commit infos, so that it does not hold up a
    /// commit for long. Returns whether it finished. Heights below `cutoff` are
    /// refused at once.
    ///
    /// It does not sync: the next commit makes it durable, and a crash before
    /// that only brings the history back.
    pub fn prune(&self, cutoff: u64, limit: usize) -> Result<bool> {
        if cutoff > self.height() {
            return Err(Error::Invalid(format!(
                "cannot prune up to height {cutoff}"
            )));
        }
        let mut txn = self.db.begin_write().map_err(db_err)?;
        txn.set_durability(Durability::None).map_err(db_err)?;
        let done = {
            let mut table = txn.open_table(TABLE).map_err(db_err)?;
            let cutoff =
                read_height(&table, CUTOFF)?.map_or(cutoff, |c| c.max(cutoff));
            put(&mut table, &meta_key(CUTOFF), &cutoff.to_be_bytes())?;
            let infos =
                keys(&table, &commit_key(0), &commit_key(cutoff), limit)?;
            for info in &infos {
                table.remove(&info[..]).map_err(db_err)?;
            }
            // Changes at the cutoff itself serve only heights below it.
            let end = changed_key(cutoff + 1, b"");
            let expired = keys(&table, &[key::CHANGED], &end, limit)?;
            for changed in &expired {
                let (height, state_key) = changed[1..].split_at(8);
                let history = [&history_prefix(state_key)?[..], height].concat();
                table.remove(&history[..]).map_err(db_err)?;
                table.remove(&changed[..]).map_err(db_err)?;
            }
            expired.len() < limit && infos.len() < limit
        };
        txn.commit().map_err(db_err)?;
        Ok(done)
    }

    /// Recomputes every summary from the live records and compares it with the
    /// persisted one. Reads the whole state.
    pub fn verify(&self) -> Result<()> {
        let view = self.latest()?;
        let mut want = self.empty_summaries();
        if view.height > 0 {
            load_summaries(&view.table, view.height, &mut want)?;
        }
        let mut got = self.empty_summaries();
        let mut current: Option<Builder> = None;
        for record in view.range(None, None, false)? {
            let (state_key, value) = record?;
            let (store, key) = split_store_key(&state_key)?;
            if !got.contains_key(&store) {
                return Err(Error::Store(format!(
                    "record in unknown store {store:?}"
                )));
            }
            if current.as_ref().is_none_or(|b| b.store() != store) {
                if let Some(done) = current.replace(Builder::new(&store)) {
                    got.insert(done.store().into(), done.finish());
                }
            }
            let sum = current.as_mut().expect("set above");
            sum.add(key.to_vec(), value).map_err(db_err)?;
        }
        if let Some(done) = current {
            got.insert(done.store().into(), done.finish());
        }
        match got.iter().find(|(store, sum)| want[*store] != **sum) {
            Some((store, _)) => Err(Error::Store(format!(
                "store {store:?} does not match its summary"
            ))),
            None => Ok(()),
        }
    }

    /// Fills an empty store from a snapshot of `height`.
    ///
    /// The records must produce `app_hash`, which has to come from a trusted
    /// source such as the light client. `extensions` then reads the items that
    /// follow them, and must read them all. State, history coverage and height
    /// are committed together at the end, so an error or a crash at any point
    /// leaves the store empty.
    pub fn restore<R: Read>(
        &self,
        height: u64,
        app_hash: [u8; 32],
        items: &mut ItemReader<R>,
        extensions: impl FnOnce(&mut ItemReader<R>) -> Result<()>,
    ) -> Result<()> {
        let mut current = self.summaries.lock().unwrap();
        if self.height() != 0 || height == 0 {
            let tip = self.height();
            return Err(Error::Store(format!(
                "restore of height {height} at tip {tip}"
            )));
        }
        let txn = begin_synced(&self.db)?;
        let next: Summaries = {
            let mut table = txn.open_table(TABLE).map_err(db_err)?;
            let next: Summaries = items
                .records(|store, key, value| {
                    put(&mut table, &live_key(&store_key(store, key)), value)
                })?
                .into_iter()
                .map(|b| (b.store().to_string(), b.finish()))
                .collect();
            if !next.keys().eq(current.keys()) {
                return Err(invalid(format!("has stores {:?}", next.keys())));
            }
            if nibiru_node_commitment::app_hash(&checksums(&next)) != app_hash {
                return Err(invalid("records do not match the app hash"));
            }
            extensions(items)?;
            if items.next_item()?.is_some() {
                return Err(invalid("items after the last extension"));
            }
            write_commit(&mut table, height, None, &next)?;
            next
        };
        txn.commit().map_err(db_err)?;
        *current = next;
        *self.head.write().unwrap() = (height, app_hash);
        self.synced.store(height, Ordering::Release);
        Ok(())
    }

    /// Checks a block and works out its effect on `table`, which holds the state
    /// that `current` summarizes.
    fn block(
        &self,
        table: &impl ReadableTable<Bytes, Bytes>,
        current: &Summaries,
        height: u64,
        batch: &Batch,
    ) -> Result<Block> {
        let tip = self.height();
        if height == 0 || (tip != 0 && height != tip + 1) {
            return Err(Error::Invalid(format!(
                "commit of height {height} at tip {tip}"
            )));
        }
        let old_value = |live: &[u8]| -> Result<Option<Vec<u8>>> {
            Ok(table.get(live).map_err(db_err)?.map(|v| v.value().to_vec()))
        };
        let removed = |store: &String| {
            current.contains_key(store) && !self.mounted.contains(store)
        };

        let mut changes: BTreeMap<String, Vec<Change>> = BTreeMap::new();
        for store in current.keys().filter(|s| removed(s)) {
            let live = live_key(&store_key(store, b""));
            let end = [&live[..live.len() - 1], &[0x02]].concat();
            for record in keys(table, &live, &end, usize::MAX)? {
                let key = split_store_key(&record[1..])?.1.to_vec();
                let old = old_value(&record)?;
                changes.entry(store.clone()).or_default().push(Change {
                    key,
                    old,
                    new: None,
                });
            }
        }
        for (state_key, new) in batch {
            let (store, key) = split_store_key(state_key)?;
            // Every record of a removed store is deleted above.
            if store.starts_with(TRANSIENT) || (new.is_none() && removed(&store))
            {
                continue;
            }
            if !self.mounted.contains(&store) {
                return Err(Error::Invalid(format!(
                    "store {store:?} is not mounted"
                )));
            }
            let old = old_value(&live_key(state_key))?;
            if old != *new {
                let change = Change {
                    key: key.to_vec(),
                    old,
                    new: new.clone(),
                };
                changes.entry(store).or_default().push(change);
            }
        }

        let mut summaries = Summaries::new();
        for store in &self.mounted {
            let mut sum = current.get(store).cloned().unwrap_or_default();
            if let Some(changes) = changes.get(store) {
                sum.apply(store, changes);
            }
            summaries.insert(store.clone(), sum);
        }
        Ok(Block { changes, summaries })
    }

    fn empty_summaries(&self) -> Summaries {
        let current = self.summaries.lock().unwrap();
        current
            .keys()
            .map(|s| (s.clone(), Summary::default()))
            .collect()
    }

    /// Opens a view of `height`, or of the tip when `None`.
    fn view(&self, height: Option<u64>) -> Result<View> {
        // The tip comes from the pinned snapshot, not from `head`, so that a
        // concurrent commit cannot separate the two.
        let txn = self.db.begin_read().map_err(db_err)?;
        let table = txn.open_table(TABLE).map_err(db_err)?;
        let tip = read_height(&table, LATEST)?.unwrap_or(0);
        let height = height.unwrap_or(tip);
        if height > tip {
            return Err(Error::Invalid(format!(
                "height {height} is above the tip {tip}"
            )));
        }
        if height < oldest(&table)? {
            return Err(Error::Pruned(height));
        }
        Ok(View {
            table,
            height,
            at_tip: height == tip,
        })
    }
}

impl StateStore for FlatStore {
    type View = View;

    fn height(&self) -> u64 {
        self.head().0
    }

    /// Before the first commit this is the hash of empty stores, where Go has
    /// none. ABCI `Info` must then answer with an empty hash.
    fn app_hash(&self) -> [u8; 32] {
        self.head().1
    }

    fn latest(&self) -> Result<View> {
        self.view(None)
    }

    fn at(&self, height: u64) -> Result<View> {
        self.view(Some(height))
    }

    fn next_app_hash(&self, height: u64, batch: &Batch) -> Result<[u8; 32]> {
        let current = self.summaries.lock().unwrap();
        let txn = self.db.begin_read().map_err(db_err)?;
        let table = txn.open_table(TABLE).map_err(db_err)?;
        let block = self.block(&table, &current, height, batch)?;
        Ok(app_hash(&checksums(&block.summaries)))
    }

    /// The first commit may have any height above zero. Later ones follow
    /// without a gap. Writes to `transient_*` stores are dropped. The block is
    /// on disk on return, unless [`FlatStore::with_background_sync`] is on.
    fn commit(&self, height: u64, batch: Batch) -> Result<[u8; 32]> {
        let mut syncing = self.syncing.lock().unwrap();
        syncing.wait()?;
        let mut current = self.summaries.lock().unwrap();
        let first = self.height() == 0;
        let mut txn = begin_synced(&self.db)?;
        if self.background {
            txn.set_durability(Durability::None).map_err(db_err)?;
        }
        let next = {
            let mut table = txn.open_table(TABLE).map_err(db_err)?;
            let block = self.block(&table, &current, height, &batch)?;
            for store in current.keys().filter(|s| !self.mounted.contains(*s)) {
                table.remove(&summary_key(store)[..]).map_err(db_err)?;
            }
            for (store, changes) in &block.changes {
                for Change { key, old, new } in changes {
                    let state_key = store_key(store, key);
                    let live = live_key(&state_key);
                    match new {
                        Some(value) => put(&mut table, &live, value)?,
                        None => {
                            table.remove(&live[..]).map_err(db_err)?;
                        }
                    }
                    // Nothing can read below the first height.
                    if !first {
                        let history = [
                            &history_prefix(&state_key)?[..],
                            &height.to_be_bytes(),
                        ]
                        .concat();
                        put(
                            &mut table,
                            &history,
                            &encode_prior(old.as_deref()),
                        )?;
                        put(&mut table, &changed_key(height, &state_key), b"")?;
                    }
                }
            }
            let next = block.summaries;
            write_commit(
                &mut table,
                height,
                (!first).then_some(&*current),
                &next,
            )?;
            next
        };
        txn.commit().map_err(db_err)?;

        let hash = app_hash(&checksums(&next));
        *current = next;
        *self.head.write().unwrap() = (height, hash);
        if self.background {
            let (db, synced) = (self.db.clone(), self.synced.clone());
            let sync = thread::Builder::new().spawn(move || {
                let result = sync_to_disk(&db);
                match &result {
                    Ok(()) => synced.store(height, Ordering::Release),
                    // Nobody may ask before the next block, so say it now.
                    Err(e) => eprintln!("block {height} is not on disk: {e}"),
                }
                result
            });
            match sync {
                Ok(sync) => syncing.running = Some(sync),
                Err(e) => {
                    syncing.failed = Some(e.to_string());
                    syncing.wait()?;
                }
            }
        } else {
            self.synced.store(height, Ordering::Release);
        }
        Ok(hash)
    }
}

/// What one block does to the committed state.
struct Block {
    /// The records that differ, by store. Includes those of removed stores.
    changes: BTreeMap<String, Vec<Change>>,
    /// The mounted stores after the block.
    summaries: Summaries,
}

/// Puts every earlier commit on disk. An empty synced commit does that in redb.
fn sync_to_disk(db: &Database) -> Result<()> {
    begin_synced(db)?.commit().map_err(db_err)
}

/// A write that is on disk once its commit returns. It costs one more fsync, so
/// that a crash cannot expose half a commit even when the values were chosen to
/// forge redb's checksums.
fn begin_synced(db: &Database) -> Result<WriteTransaction> {
    let mut txn = db.begin_write().map_err(db_err)?;
    txn.set_two_phase_commit(true);
    Ok(txn)
}

/// Writes everything but the records of a height. `previous` is `None` for the
/// first one.
fn write_commit(
    table: &mut redb::Table<Bytes, Bytes>,
    height: u64,
    previous: Option<&Summaries>,
    next: &Summaries,
) -> Result<()> {
    for (store, sum) in next {
        if previous.is_none_or(|p| p.get(store) != Some(sum)) {
            put(table, &summary_key(store), &sum.to_bytes())?;
        }
    }
    if previous.is_none() {
        put(table, &meta_key(OLDEST), &height.to_be_bytes())?;
    }
    let info = CommitInfo::new(height, &checksums(next));
    put(table, &commit_key(height), &info.encode_to_vec())?;
    put(table, &meta_key(LATEST), &height.to_be_bytes())
}

/// The first `limit` keys in `[from, to)`.
fn keys(
    table: &impl ReadableTable<Bytes, Bytes>,
    from: &[u8],
    to: &[u8],
    limit: usize,
) -> Result<Vec<Vec<u8>>> {
    let records = table.range(from..to).map_err(db_err)?;
    records
        .take(limit)
        .map(|r| Ok(r.map_err(db_err)?.0.value().to_vec()))
        .collect()
}

fn store_names(stores: &[&str]) -> Result<BTreeSet<String>> {
    if stores.is_empty() || stores.contains(&"") {
        return Err(Error::Invalid("stores need non-empty names".into()));
    }
    if stores.iter().any(|s| s.starts_with(TRANSIENT)) {
        return Err(Error::Invalid("transient stores are not mounted".into()));
    }
    let names: BTreeSet<String> = stores.iter().map(|s| s.to_string()).collect();
    if names.len() != stores.len() {
        return Err(Error::Invalid("a store is listed twice".into()));
    }
    Ok(names)
}

fn put(
    table: &mut redb::Table<Bytes, Bytes>,
    key: &[u8],
    value: &[u8],
) -> Result<()> {
    table.insert(key, value).map_err(db_err)?;
    Ok(())
}

fn read_height(
    table: &impl ReadableTable<Bytes, Bytes>,
    name: &str,
) -> Result<Option<u64>> {
    let value = table.get(&meta_key(name)[..]).map_err(db_err)?;
    value.map(|v| decode_height(v.value())).transpose()
}

fn oldest(table: &impl ReadableTable<Bytes, Bytes>) -> Result<u64> {
    let first = read_height(table, OLDEST)?.unwrap_or(0);
    Ok(first.max(read_height(table, CUTOFF)?.unwrap_or(0)))
}

fn checksums(summaries: &Summaries) -> BTreeMap<String, [u8; 32]> {
    summaries
        .iter()
        .map(|(s, sum)| (s.clone(), sum.checksum()))
        .collect()
}

fn corrupt(what: &str, height: u64) -> Error {
    Error::Store(format!("corrupt {what} at height {height}"))
}

pub(crate) fn read_commit_info(
    table: &impl ReadableTable<Bytes, Bytes>,
    height: u64,
) -> Result<CommitInfo> {
    let value = table.get(&commit_key(height)[..]).map_err(db_err)?;
    value
        .and_then(|v| CommitInfo::decode(v.value()).ok())
        .ok_or_else(|| corrupt("commit info", height))
}

/// Fills `summaries` from the database, checking its stores and checksums
/// against the commit info of `height`.
fn load_summaries(
    table: &impl ReadableTable<Bytes, Bytes>,
    height: u64,
    summaries: &mut Summaries,
) -> Result<()> {
    let info = read_commit_info(table, height)?;
    if !info
        .store_infos
        .iter()
        .map(|s| &s.name)
        .eq(summaries.keys())
    {
        let committed: Vec<_> =
            info.store_infos.iter().map(|s| &s.name).collect();
        return Err(Error::Invalid(format!(
            "database has stores {committed:?}, not {:?}",
            summaries.keys()
        )));
    }
    for (store, sum) in summaries.iter_mut() {
        *sum = table
            .get(&summary_key(store)[..])
            .map_err(db_err)?
            .and_then(|v| Some(Summary::from_bytes(v.value().try_into().ok()?)))
            .ok_or_else(|| corrupt("summary", height))?;
    }
    if info != CommitInfo::new(height, &checksums(summaries)) {
        return Err(corrupt("summary checksum", height));
    }
    Ok(())
}

/// `cosmos.base.store.v1beta1.CommitInfo`, without its timestamp.
#[derive(Clone, PartialEq, prost::Message)]
pub(crate) struct CommitInfo {
    #[prost(int64, tag = "1")]
    version: i64,
    #[prost(message, repeated, tag = "2")]
    pub(crate) store_infos: Vec<StoreInfo>,
}

#[derive(Clone, PartialEq, prost::Message)]
pub(crate) struct StoreInfo {
    #[prost(string, tag = "1")]
    pub(crate) name: String,
    #[prost(message, required, tag = "2")]
    pub(crate) commit_id: CommitId,
}

#[derive(Clone, PartialEq, prost::Message)]
pub(crate) struct CommitId {
    #[prost(int64, tag = "1")]
    version: i64,
    #[prost(bytes = "vec", tag = "2")]
    pub(crate) hash: Vec<u8>,
}

impl CommitInfo {
    fn new(height: u64, checksums: &BTreeMap<String, [u8; 32]>) -> Self {
        let version = height as i64;
        let store_infos = checksums
            .iter()
            .map(|(name, sum)| StoreInfo {
                name: name.clone(),
                commit_id: CommitId {
                    version,
                    hash: sum.to_vec(),
                },
            })
            .collect();
        Self {
            version,
            store_infos,
        }
    }
}

#[cfg(test)]
#[path = "store_test.rs"]
mod tests;
