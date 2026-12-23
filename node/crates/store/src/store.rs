use std::collections::BTreeMap;
use std::path::Path;
use std::sync::{Mutex, RwLock};

use nibiru_node_commitment::{app_hash, Change, Summary};
use nibiru_node_types::{Batch, Error, KvRead, Result, StateStore};
use prost::Message;
use redb::{Database, Durability, ReadableDatabase, ReadableTable, TableDefinition};

use crate::key::{
    self, changed_key, commit_key, decode_height, encode_prior, history_prefix, live_key,
    meta_key, split_store_key, summary_key,
};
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
    db: Database,
    /// Height and app hash of the last durable commit.
    head: RwLock<(u64, [u8; 32])>,
    /// Summaries at `head`. Held for the whole of a commit.
    summaries: Mutex<Summaries>,
}

impl FlatStore {
    /// Opens or creates the store. `stores` names every mounted store, because
    /// the app hash covers empty ones too. It must match what the database was
    /// last committed with.
    pub fn open(path: impl AsRef<Path>, stores: &[&str]) -> Result<Self> {
        Self::from_db(Database::create(path).map_err(db_err)?, stores)
    }

    pub(crate) fn from_db(db: Database, stores: &[&str]) -> Result<Self> {
        if stores.is_empty() || stores.contains(&"") {
            return Err(Error::Invalid("stores need non-empty names".into()));
        }
        if stores.iter().any(|s| s.starts_with(TRANSIENT)) {
            return Err(Error::Invalid("transient stores are not mounted".into()));
        }
        let mut summaries: Summaries =
            stores.iter().map(|s| (s.to_string(), Summary::default())).collect();
        if summaries.len() != stores.len() {
            return Err(Error::Invalid("a store is listed twice".into()));
        }

        let txn = db.begin_write().map_err(db_err)?;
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
            db,
            head: RwLock::new((height, hash)),
            summaries: Mutex::new(summaries),
        })
    }

    /// The oldest height [`StateStore::at`] can serve.
    pub fn oldest(&self) -> Result<u64> {
        oldest(&self.latest()?.table)
    }

    /// Drops history that only heights below `cutoff` need, removing at most
    /// `limit` changes so that it does not hold up a commit for long. Returns
    /// whether it finished. Heights below `cutoff` are refused at once.
    ///
    /// It does not sync: the next commit makes it durable, and a crash before
    /// that only brings the history back.
    pub fn prune(&self, cutoff: u64, limit: usize) -> Result<bool> {
        if cutoff > self.height() {
            return Err(Error::Invalid(format!("cannot prune up to height {cutoff}")));
        }
        let mut txn = self.db.begin_write().map_err(db_err)?;
        txn.set_durability(Durability::None).map_err(db_err)?;
        let done = {
            let mut table = txn.open_table(TABLE).map_err(db_err)?;
            let cutoff = read_height(&table, CUTOFF)?.map_or(cutoff, |c| c.max(cutoff));
            put(&mut table, &meta_key(CUTOFF), &cutoff.to_be_bytes())?;
            let (from, to) = (commit_key(0), commit_key(cutoff));
            table
                .retain_in(&from[..]..&to[..], |_, _| false)
                .map_err(db_err)?;

            // Changes at the cutoff itself serve only heights below it.
            let (from, to) = ([key::CHANGED], changed_key(cutoff + 1, b""));
            let expired = table
                .range(&from[..]..&to[..])
                .map_err(db_err)?
                .take(limit)
                .map(|r| Ok(r.map_err(db_err)?.0.value().to_vec()))
                .collect::<Result<Vec<_>>>()?;
            for changed in &expired {
                let (height, state_key) = changed[1..].split_at(8);
                let history = [&history_prefix(state_key)?[..], height].concat();
                table.remove(&history[..]).map_err(db_err)?;
                table.remove(&changed[..]).map_err(db_err)?;
            }
            expired.len() < limit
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
        for record in view.range(None, None, false)? {
            let (state_key, value) = record?;
            let (store, key) = split_store_key(&state_key)?;
            got.get_mut(&store)
                .ok_or_else(|| Error::Store(format!("record in unknown store {store:?}")))?
                .add(&store, key, &value);
        }
        match got.iter().find(|(store, sum)| want[*store] != **sum) {
            Some((store, _)) => {
                Err(Error::Store(format!("store {store:?} does not match its summary")))
            }
            None => Ok(()),
        }
    }

    fn empty_summaries(&self) -> Summaries {
        let current = self.summaries.lock().unwrap();
        current.keys().map(|s| (s.clone(), Summary::default())).collect()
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
            return Err(Error::Invalid(format!("height {height} is above the tip {tip}")));
        }
        if height < oldest(&table)? {
            return Err(Error::Pruned(height));
        }
        Ok(View { table, height, at_tip: height == tip })
    }
}

impl StateStore for FlatStore {
    type View = View;

    fn height(&self) -> u64 {
        self.head.read().unwrap().0
    }

    fn app_hash(&self) -> [u8; 32] {
        self.head.read().unwrap().1
    }

    fn latest(&self) -> Result<View> {
        self.view(None)
    }

    fn at(&self, height: u64) -> Result<View> {
        self.view(Some(height))
    }

    /// The first commit may have any height above zero. Later ones follow
    /// without a gap. Writes to `transient_*` stores are dropped.
    fn commit(&self, height: u64, batch: Batch) -> Result<[u8; 32]> {
        let mut current = self.summaries.lock().unwrap();
        let tip = self.height();
        let first = tip == 0;
        if height == 0 || (!first && height != tip + 1) {
            return Err(Error::Invalid(format!("commit of height {height} at tip {tip}")));
        }

        let mut next = current.clone();
        let txn = self.db.begin_write().map_err(db_err)?;
        {
            let mut table = txn.open_table(TABLE).map_err(db_err)?;
            let mut changes: BTreeMap<String, Vec<Change>> = BTreeMap::new();
            for (state_key, new) in batch {
                let (store, key) = split_store_key(&state_key)?;
                if store.starts_with(TRANSIENT) {
                    continue;
                }
                if !next.contains_key(&store) {
                    return Err(Error::Invalid(format!("store {store:?} is not mounted")));
                }
                let live = live_key(&state_key);
                let old =
                    table.get(&live[..]).map_err(db_err)?.map(|v| v.value().to_vec());
                if old == new {
                    continue;
                }
                match &new {
                    Some(value) => put(&mut table, &live, value)?,
                    None => {
                        table.remove(&live[..]).map_err(db_err)?;
                    }
                }
                // Nothing can read below the first height.
                if !first {
                    let history =
                        [&history_prefix(&state_key)?[..], &height.to_be_bytes()].concat();
                    put(&mut table, &history, &encode_prior(old.as_deref()))?;
                    put(&mut table, &changed_key(height, &state_key), b"")?;
                }
                let key = key.to_vec();
                changes.entry(store).or_default().push(Change { key, old, new });
            }

            for (store, changes) in &changes {
                next.get_mut(store).expect("checked above").apply(store, changes);
            }
            for (store, sum) in &next {
                if first || changes.contains_key(store) {
                    put(&mut table, &summary_key(store), &sum.to_bytes())?;
                }
            }
            if first {
                put(&mut table, &meta_key(OLDEST), &height.to_be_bytes())?;
            }
            let info = CommitInfo::new(height, &checksums(&next));
            put(&mut table, &commit_key(height), &info.encode_to_vec())?;
            put(&mut table, &meta_key(LATEST), &height.to_be_bytes())?;
        }
        txn.commit().map_err(db_err)?;

        let hash = app_hash(&checksums(&next));
        *current = next;
        *self.head.write().unwrap() = (height, hash);
        Ok(hash)
    }
}

fn put(table: &mut redb::Table<Bytes, Bytes>, key: &[u8], value: &[u8]) -> Result<()> {
    table.insert(key, value).map_err(db_err)?;
    Ok(())
}

fn read_height(table: &impl ReadableTable<Bytes, Bytes>, name: &str) -> Result<Option<u64>> {
    let value = table.get(&meta_key(name)[..]).map_err(db_err)?;
    value.map(|v| decode_height(v.value())).transpose()
}

fn oldest(table: &impl ReadableTable<Bytes, Bytes>) -> Result<u64> {
    let first = read_height(table, OLDEST)?.unwrap_or(0);
    Ok(first.max(read_height(table, CUTOFF)?.unwrap_or(0)))
}

fn checksums(summaries: &Summaries) -> BTreeMap<String, [u8; 32]> {
    summaries.iter().map(|(s, sum)| (s.clone(), sum.checksum())).collect()
}

/// Fills `summaries` from the database, checking its stores and checksums
/// against the commit info of `height`.
fn load_summaries(
    table: &impl ReadableTable<Bytes, Bytes>,
    height: u64,
    summaries: &mut Summaries,
) -> Result<()> {
    let corrupt = |what: &str| Error::Store(format!("corrupt {what} at height {height}"));
    let info = table
        .get(&commit_key(height)[..])
        .map_err(db_err)?
        .and_then(|v| CommitInfo::decode(v.value()).ok())
        .ok_or_else(|| corrupt("commit info"))?;
    if !info.store_infos.iter().map(|s| &s.name).eq(summaries.keys()) {
        let committed: Vec<_> = info.store_infos.iter().map(|s| &s.name).collect();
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
            .ok_or_else(|| corrupt("summary"))?;
    }
    if info != CommitInfo::new(height, &checksums(summaries)) {
        return Err(corrupt("summary checksum"));
    }
    Ok(())
}

/// `cosmos.base.store.v1beta1.CommitInfo`, without its timestamp.
#[derive(Clone, PartialEq, prost::Message)]
struct CommitInfo {
    #[prost(int64, tag = "1")]
    version: i64,
    #[prost(message, repeated, tag = "2")]
    store_infos: Vec<StoreInfo>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct StoreInfo {
    #[prost(string, tag = "1")]
    name: String,
    #[prost(message, required, tag = "2")]
    commit_id: CommitId,
}

#[derive(Clone, PartialEq, prost::Message)]
struct CommitId {
    #[prost(int64, tag = "1")]
    version: i64,
    #[prost(bytes = "vec", tag = "2")]
    hash: Vec<u8>,
}

impl CommitInfo {
    fn new(height: u64, checksums: &BTreeMap<String, [u8; 32]>) -> Self {
        let version = height as i64;
        let store_infos = checksums
            .iter()
            .map(|(name, sum)| StoreInfo {
                name: name.clone(),
                commit_id: CommitId { version, hash: sum.to_vec() },
            })
            .collect();
        Self { version, store_infos }
    }
}

#[cfg(test)]
#[path = "store_test.rs"]
mod tests;
