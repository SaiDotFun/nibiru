use std::collections::BTreeMap;
use std::path::Path;
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};

use nibiru_bft::EvidencePool;
use nibiru_bft_state::{Error, Result, Store};
use nibiru_bft_types::proto::{evidence as pb, Message};
use nibiru_bft_types::*;
use redb::{
    Database, ReadableDatabase, ReadableTable, TableDefinition, WriteTransaction,
};
use tokio::sync::watch;
use tracing::{error, info, warn};

use crate::verify::{ensure, is_expired, verify};

/// Height and hash. The order is by age.
type Key = (i64, Hash);
type Table = TableDefinition<'static, (i64, &'static [u8]), &'static [u8]>;

/// Verified, and not in a block yet.
const PENDING: Table = TableDefinition::new("pending");
/// In a block. The values are empty.
const COMMITTED: Table = TableDefinition::new("committed");

/// Pairs of votes from consensus that may wait for their height to finish.
const MAX_REPORTED: usize = 1_000;

/// Evidence that waits for a block, on disk, and the hashes of all evidence
/// that is in one.
pub struct Pool {
    db: Database,
    store: Arc<Store>,
    inner: Mutex<Inner>,
    /// Changes whenever there is new evidence to gossip.
    added: watch::Sender<()>,
}

struct Inner {
    state: State,
    /// The same as in the database.
    pending: BTreeMap<Key, Arc<Evidence>>,
    reported: Vec<(Vote, Vote)>,
}

fn key(ev: &Evidence) -> Key {
    (ev.height(), ev.hash())
}

impl Pool {
    /// `store` must hold a state, so open the pool after the handshake.
    pub fn open(path: &Path, store: Arc<Store>) -> Result<Self> {
        let state = store.state()?.ok_or_else(|| {
            Error::Invalid("no state for the evidence pool".into())
        })?;
        let db = Database::create(path)?;
        let txn = db.begin_write()?;
        txn.open_table(COMMITTED)?;
        let mut pending = BTreeMap::new();
        for entry in txn.open_table(PENDING)?.iter()? {
            let ev = decode(entry?.1.value())?;
            pending.insert(key(&ev), Arc::new(ev));
        }
        txn.commit()?;
        let pool = Self {
            db,
            store,
            inner: Mutex::new(Inner {
                state,
                pending,
                reported: vec![],
            }),
            added: watch::Sender::new(()),
        };
        pool.settle(&mut pool.lock(), &[])?;
        Ok(pool)
    }

    /// Checks evidence from a peer or a client and keeps it if it is new.
    /// An `Invalid` or `Types` error is the sender's fault.
    pub fn add(&self, ev: Evidence) -> Result<()> {
        ev.validate()?;
        let mut inner = self.lock();
        let key = key(&ev);
        if inner.pending.contains_key(&key) || self.is_committed(&key)? {
            return Ok(());
        }
        verify(&ev, &inner.state, &self.store)?;
        self.insert(&mut inner, key, ev)
    }

    /// All pending evidence, oldest first, and the state that it is valid for.
    pub(crate) fn to_gossip(&self) -> (Vec<Arc<Evidence>>, EvidenceParams) {
        let inner = self.lock();
        let params = inner.state.consensus_params.evidence;
        (inner.pending.values().cloned().collect(), params)
    }

    pub(crate) fn watch(&self) -> watch::Receiver<()> {
        self.added.subscribe()
    }

    fn lock(&self) -> MutexGuard<'_, Inner> {
        self.inner.lock().unwrap_or_else(PoisonError::into_inner)
    }

    fn is_committed(&self, (height, hash): &Key) -> Result<bool> {
        let table = self.db.begin_read()?.open_table(COMMITTED)?;
        let found = table.get((*height, &hash[..]))?;
        Ok(found.is_some())
    }

    fn write(
        &self,
        work: impl FnOnce(&WriteTransaction) -> Result<()>,
    ) -> Result<()> {
        let txn = self.db.begin_write()?;
        work(&txn)?;
        Ok(txn.commit()?)
    }

    fn insert(&self, inner: &mut Inner, key: Key, ev: Evidence) -> Result<()> {
        let bytes = pb::Evidence::from(&ev).encode_to_vec();
        self.write(|txn| {
            txn.open_table(PENDING)?
                .insert((key.0, &key.1[..]), &bytes[..])?;
            Ok(())
        })?;
        info!(height = key.0, hash = ?key.1, "new evidence of a broken rule");
        inner.pending.insert(key, Arc::new(ev));
        self.added.send_replace(());
        Ok(())
    }

    /// Marks evidence as committed, and drops what is committed or too old.
    fn settle(&self, inner: &mut Inner, committed: &[Evidence]) -> Result<()> {
        let committed: Vec<_> = committed.iter().map(key).collect();
        let state = &inner.state;
        let done: Vec<_> = inner
            .pending
            .iter()
            .filter(|(key, ev)| committed.contains(key) || is_expired(ev, state))
            .map(|(key, _)| key.clone())
            .collect();
        if committed.is_empty() && done.is_empty() {
            return Ok(());
        }
        self.write(|txn| {
            let mut table = txn.open_table(COMMITTED)?;
            for (height, hash) in &committed {
                table.insert((*height, &hash[..]), &[][..])?;
            }
            let mut table = txn.open_table(PENDING)?;
            for (height, hash) in &done {
                table.remove((*height, &hash[..]))?;
            }
            Ok(())
        })?;
        for key in &done {
            inner.pending.remove(key);
        }
        Ok(())
    }

    /// Makes evidence of two votes, now that their height has a block.
    fn add_reported(
        &self,
        inner: &mut Inner,
        first: Vote,
        second: Vote,
    ) -> Result<()> {
        let height = first.height;
        let state = &inner.state;
        ensure!(
            height <= state.last_block_height,
            "conflicting votes from height {height}, which has no block"
        );
        let missing =
            || Error::Invalid(format!("no block or validators for {height}"));
        let ev = if height == state.last_block_height {
            let (time, vals) = (state.last_block_time, &state.last_validators);
            DuplicateVoteEvidence::new(first, second, time, vals)?
        } else {
            let time = self.store.meta(height)?.ok_or_else(missing)?.header.time;
            let vals = self.store.validators(height)?.ok_or_else(missing)?;
            DuplicateVoteEvidence::new(first, second, time, &vals)?
        };
        let ev = Evidence::DuplicateVote(Box::new(ev));
        let key = key(&ev);
        if inner.pending.contains_key(&key) || self.is_committed(&key)? {
            return Ok(());
        }
        self.insert(inner, key, ev)
    }

    fn check_all(&self, evidence: &[Evidence]) -> Result<()> {
        let mut inner = self.lock();
        let mut seen = Vec::new();
        for ev in evidence {
            let key = key(ev);
            // Two attacks can have one hash, so check those again.
            let light = matches!(ev, Evidence::LightClientAttack(_));
            if light || !inner.pending.contains_key(&key) {
                ensure!(
                    !self.is_committed(&key)?,
                    "evidence was committed before"
                );
                verify(ev, &inner.state, &self.store)?;
                self.insert(&mut inner, key.clone(), ev.clone())?;
            }
            ensure!(!seen.contains(&key), "evidence is listed twice");
            seen.push(key);
        }
        Ok(())
    }
}

impl EvidencePool for Pool {
    fn pending(&self, max_bytes: i64) -> (Vec<Evidence>, i64) {
        let mut size = 0;
        let mut evidence = Vec::new();
        for ev in self.lock().pending.values() {
            let with = size + evidence_size(std::slice::from_ref(&**ev));
            if max_bytes != -1 && with > max_bytes {
                break;
            }
            size = with;
            evidence.push(Evidence::clone(ev));
        }
        (evidence, size)
    }

    fn check(&self, evidence: &[Evidence]) -> nibiru_bft::Result<()> {
        Ok(self.check_all(evidence)?)
    }

    fn update(&self, state: &State, committed: &[Evidence]) {
        let mut inner = self.lock();
        inner.state = state.clone();
        for (first, second) in std::mem::take(&mut inner.reported) {
            if let Err(err) = self.add_reported(&mut inner, first, second) {
                warn!(%err, "could not make evidence of conflicting votes");
            }
        }
        if let Err(err) = self.settle(&mut inner, committed) {
            error!(%err, "could not update the evidence database");
        }
    }

    fn report_conflicting_votes(&self, first: Vote, second: Vote) {
        let mut inner = self.lock();
        if inner.reported.len() < MAX_REPORTED {
            inner.reported.push((first, second));
        }
    }
}

fn decode(bytes: &[u8]) -> Result<Evidence> {
    let corrupt = |reason: String| Error::Corrupt {
        what: "evidence",
        reason,
    };
    let ev = pb::Evidence::decode(bytes).map_err(|e| corrupt(e.to_string()))?;
    ev.try_into()
        .map_err(|e: nibiru_bft_types::Error| corrupt(e.to_string()))
}

#[cfg(test)]
#[path = "pool_test.rs"]
mod tests;
