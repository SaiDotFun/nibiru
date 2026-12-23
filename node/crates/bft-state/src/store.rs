use std::fs::{self, File};
use std::io;
use std::path::Path;

use nibiru_bft_types::proto::{abci, state as state_pb, types as pb, Message};
use nibiru_bft_types::{
    Block, BlockMeta, Commit, ConsensusParams, ExtendedCommit, Part, PartSet,
    State, ValidatorSet,
};
use redb::{
    CompactionMode, Database, DatabaseError, ReadTransaction, ReadableDatabase,
    ReadableTable, TableDefinition, WriteTransaction,
};

use crate::error::ensure;
use crate::update::next_height;
use crate::{Error, Result};

type ByHeight = TableDefinition<'static, i64, &'static [u8]>;

const METAS: ByHeight = TableDefinition::new("block_metas");
/// Keyed by height and part index. Blocks are stored only here.
const PARTS: TableDefinition<(i64, u32), &[u8]> =
    TableDefinition::new("block_parts");
const HEIGHTS: TableDefinition<&[u8], i64> =
    TableDefinition::new("heights_by_hash");
/// The commit for each height that the next block carries.
const COMMITS: ByHeight = TableDefinition::new("commits");
/// The commit with which this node decided each height.
const SEEN_COMMITS: ByHeight = TableDefinition::new("seen_commits");
const EXTENDED_COMMITS: ByHeight = TableDefinition::new("extended_commits");
const RESULTS: ByHeight = TableDefinition::new("results");
/// Sets at the heights where they changed and at checkpoints. The set of any
/// other height is the entry before it, with the proposer rotated.
const VALIDATORS: ByHeight = TableDefinition::new("validators");
/// Parameters at the heights where they changed.
const PARAMS: ByHeight = TableDefinition::new("consensus_params");
const STATE: TableDefinition<(), &[u8]> = TableDefinition::new("state");

/// Limits how far a loaded validator set is rotated.
const CHECKPOINT: i64 = 10_000;
/// Limits the size of one pruning transaction.
const PRUNE_AT_ONCE: i64 = 1_000;

/// Blocks, results and consensus state in one file. Each `save` is on disk when
/// it returns. Readers see the last completed save and never wait for a writer.
pub struct Store {
    db: Database,
    discard_results: bool,
}

/// Opens a database, or creates it and its directory so that a power cut cannot
/// take the new file away: its name is in the directory, which redb does not
/// sync.
pub fn open_database(path: &Path) -> Result<Database> {
    let dir = directory(path);
    create_directory(dir).map_err(redb::Error::Io)?;
    let db = Database::create(path)?;
    File::open(dir)
        .and_then(|dir| dir.sync_all())
        .map_err(redb::Error::Io)?;
    Ok(db)
}

/// Gives the space of deleted entries back to the file system. Refuses a database
/// that a node has open.
pub fn compact_database(path: &Path) -> Result<()> {
    let mut db = Database::open(path).map_err(|err| match err {
        DatabaseError::DatabaseAlreadyOpen => Error::Invalid(
            "a node is using this database, stop the node first".into(),
        ),
        err => err.into(),
    })?;
    db.compact(CompactionMode::default())?;
    Ok(())
}

fn directory(path: &Path) -> &Path {
    match path.parent() {
        Some(dir) if dir != Path::new("") => dir,
        _ => Path::new("."),
    }
}

/// Creates what is missing of `dir`, and syncs the name of each new directory.
fn create_directory(dir: &Path) -> io::Result<()> {
    if dir.is_dir() {
        return Ok(());
    }
    let above = directory(dir);
    create_directory(above)?;
    fs::create_dir(dir)?;
    File::open(above)?.sync_all()
}

impl Store {
    pub fn open(path: &Path) -> Result<Self> {
        let store = Self {
            db: open_database(path)?,
            discard_results: false,
        };
        // Creates the tables, so that reads need not handle missing ones.
        store.write(|txn| {
            for table in [
                METAS,
                COMMITS,
                SEEN_COMMITS,
                EXTENDED_COMMITS,
                RESULTS,
                VALIDATORS,
                PARAMS,
            ] {
                txn.open_table(table)?;
            }
            txn.open_table(PARTS)?;
            txn.open_table(HEIGHTS)?;
            txn.open_table(STATE)?;
            Ok(())
        })?;
        Ok(store)
    }

    /// From now on, keeps the results of the last block only. A restart needs
    /// those.
    pub fn discard_results(mut self) -> Self {
        self.discard_results = true;
        self
    }

    // Blocks

    /// The first stored block, or 0 if there is none.
    pub fn base(&self) -> Result<i64> {
        let parts = self.read()?.open_table(PARTS)?;
        let first = parts.first()?;
        Ok(first.map_or(0, |(key, _)| key.value().0))
    }

    /// The last stored block, or 0 if there is none.
    pub fn height(&self) -> Result<i64> {
        let parts = self.read()?.open_table(PARTS)?;
        let last = parts.last()?;
        Ok(last.map_or(0, |(key, _)| key.value().0))
    }

    /// Saves a decided block with the precommits that decided it. `extensions`
    /// tells whether vote extensions are on at this height.
    pub fn save_block(
        &self,
        block: &Block,
        parts: &PartSet,
        seen: &ExtendedCommit,
        extensions: bool,
    ) -> Result<()> {
        let (height, last) = (block.header.height, self.height()?);
        ensure!(
            last == 0 || height == last + 1,
            "block {height} does not follow block {last}"
        );
        ensure!(parts.is_complete(), "block {height} has missing parts");
        let meta = BlockMeta::new(block, parts);
        ensure!(
            (seen.height, &seen.block_id) == (height, &meta.block_id),
            "seen commit is not for block {height}"
        );
        seen.ensure_extensions(extensions)?;
        self.write(|txn| {
            {
                let mut table = txn.open_table(PARTS)?;
                for part in
                    (0..parts.header().total).filter_map(|i| parts.part(i))
                {
                    let bytes = pb::Part::from(&**part).encode_to_vec();
                    table.insert((height, part.index), &bytes[..])?;
                }
            }
            txn.open_table(HEIGHTS)?
                .insert(&meta.block_id.hash[..], height)?;
            put(txn, METAS, height, &pb::BlockMeta::from(&meta))?;
            put(
                txn,
                COMMITS,
                height - 1,
                &pb::Commit::from(&block.last_commit),
            )?;
            put(
                txn,
                SEEN_COMMITS,
                height,
                &pb::Commit::from(&seen.to_commit()),
            )?;
            if extensions {
                put(
                    txn,
                    EXTENDED_COMMITS,
                    height,
                    &pb::ExtendedCommit::from(seen),
                )?;
            }
            Ok(())
        })
    }

    /// Saves the commit of a height whose block this node will not have, after
    /// state sync.
    pub fn save_seen_commit(&self, commit: &Commit) -> Result<()> {
        self.write(|txn| {
            put(txn, SEEN_COMMITS, commit.height, &pb::Commit::from(commit))
        })
    }

    pub fn block(&self, height: i64) -> Result<Option<Block>> {
        let table = self.read()?.open_table(PARTS)?;
        let mut data = Vec::new();
        for entry in table.range((height, 0)..=(height, u32::MAX))? {
            let (_, part) = entry?;
            let part: pb::Part = decode("block part", part.value())?;
            data.extend_from_slice(&part.bytes);
        }
        if data.is_empty() {
            return Ok(None);
        }
        Block::decode(data.into())
            .map(Some)
            .map_err(|e| corrupt("block", e))
    }

    pub fn part(&self, height: i64, index: u32) -> Result<Option<Part>> {
        let table = self.read()?.open_table(PARTS)?;
        let Some(part) = table.get((height, index))? else {
            return Ok(None);
        };
        convert::<pb::Part, _>("block part", part.value()).map(Some)
    }

    pub fn meta(&self, height: i64) -> Result<Option<BlockMeta>> {
        self.get::<pb::BlockMeta, _>(METAS, height, "block meta")
    }

    pub fn height_of(&self, hash: &[u8]) -> Result<Option<i64>> {
        let table = self.read()?.open_table(HEIGHTS)?;
        let height = table.get(hash)?;
        Ok(height.map(|height| height.value()))
    }

    /// The commit for `height` that block `height + 1` carries.
    pub fn commit(&self, height: i64) -> Result<Option<Commit>> {
        self.get::<pb::Commit, _>(COMMITS, height, "commit")
    }

    pub fn seen_commit(&self, height: i64) -> Result<Option<Commit>> {
        self.get::<pb::Commit, _>(SEEN_COMMITS, height, "seen commit")
    }

    pub fn extended_commit(
        &self,
        height: i64,
    ) -> Result<Option<ExtendedCommit>> {
        self.get::<pb::ExtendedCommit, _>(
            EXTENDED_COMMITS,
            height,
            "extended commit",
        )
    }

    // State

    /// Saves what the application returned, before it commits. If the node
    /// stops between that commit and [`Self::save_state`], it finishes the
    /// block from this.
    pub fn save_results(
        &self,
        height: i64,
        results: &abci::ResponseFinalizeBlock,
    ) -> Result<()> {
        self.write(|txn| {
            if self.discard_results {
                let first = {
                    let table = txn.open_table(RESULTS)?;
                    let first = table.first()?;
                    first.map_or(height, |(first, _)| first.value())
                };
                // The setting may be new, with many old results.
                let below = height.min(first + PRUNE_AT_ONCE);
                delete_below(txn, RESULTS, below)?;
            }
            put(txn, RESULTS, height, results)
        })
    }

    pub fn results(
        &self,
        height: i64,
    ) -> Result<Option<abci::ResponseFinalizeBlock>> {
        let table = self.read()?.open_table(RESULTS)?;
        let results = table.get(height)?;
        results
            .map(|r| decode("block results", r.value()))
            .transpose()
    }

    /// `None` in a new database.
    pub fn state(&self) -> Result<Option<State>> {
        let table = self.read()?.open_table(STATE)?;
        let state = table.get(())?;
        state
            .map(|s| convert::<state_pb::State, _>("state", s.value()))
            .transpose()
    }

    /// Saves the state after a block, or the genesis state.
    pub fn save_state(&self, state: &State) -> Result<()> {
        let next = next_height(state);
        self.write(|txn| {
            if state.last_block_height == 0 {
                put_validators(txn, next, &state.validators)?;
            }
            let after = next + 1;
            if state.last_height_validators_changed == after
                || after % CHECKPOINT == 0
            {
                put_validators(txn, after, &state.next_validators)?;
            }
            if state.last_height_consensus_params_changed == next {
                put(
                    txn,
                    PARAMS,
                    next,
                    &pb::ConsensusParams::from(&state.consensus_params),
                )?;
            }
            put_state(txn, state)
        })
    }

    /// Saves a state that came from a snapshot, into a store without earlier
    /// heights.
    pub fn bootstrap(&self, state: &State) -> Result<()> {
        let next = next_height(state);
        self.write(|txn| {
            if !state.last_validators.is_empty() {
                put_validators(txn, next - 1, &state.last_validators)?;
            }
            put_validators(txn, next, &state.validators)?;
            put_validators(txn, next + 1, &state.next_validators)?;
            put(
                txn,
                PARAMS,
                next,
                &pb::ConsensusParams::from(&state.consensus_params),
            )?;
            put_state(txn, state)
        })
    }

    /// The validators of a height, up to two after the last block. `None` for
    /// later heights and for pruned ones.
    pub fn validators(&self, height: i64) -> Result<Option<ValidatorSet>> {
        let txn = self.read()?;
        if height > saved_next_height(&txn)? + 1 {
            return Ok(None);
        }
        let table = txn.open_table(VALIDATORS)?;
        let Some(entry) = table.range(..=height)?.next_back() else {
            return Ok(None);
        };
        let (from, set) = entry?;
        let mut set: ValidatorSet =
            convert::<pb::ValidatorSet, _>("validator set", set.value())?;
        let rounds = u32::try_from(height - from.value())
            .map_err(|e| corrupt("validator set", e))?;
        if rounds > 0 {
            set.increment_proposer_priority(rounds);
        }
        Ok(Some(set))
    }

    /// The parameters of a height, up to one after the last block.
    pub fn consensus_params(
        &self,
        height: i64,
    ) -> Result<Option<ConsensusParams>> {
        let txn = self.read()?;
        if height > saved_next_height(&txn)? {
            return Ok(None);
        }
        let table = txn.open_table(PARAMS)?;
        let Some(entry) = table.range(..=height)?.next_back() else {
            return Ok(None);
        };
        let (_, params) = entry?;
        convert::<pb::ConsensusParams, _>("consensus params", params.value())
            .map(Some)
    }

    // Pruning

    /// Deletes blocks below `retain`, at most [`PRUNE_AT_ONCE`] per call. Call
    /// it after every block and it catches up. Headers, commits and validators
    /// stay as long as evidence from their height is valid.
    pub fn prune(&self, retain: i64, state: &State) -> Result<()> {
        ensure!(
            retain <= state.last_block_height,
            "cannot prune to {retain}, after the last block {}",
            state.last_block_height
        );
        let base = self.base()?;
        if base == 0 || retain <= base {
            return Ok(());
        }
        let retain = retain.min(base + PRUNE_AT_ONCE);
        self.write(|txn| {
            let mut metas = txn.open_table(METAS)?;
            {
                let mut heights = txn.open_table(HEIGHTS)?;
                for entry in metas.range(base..retain)? {
                    let meta = parse_meta(entry?.1.value())?;
                    heights.remove(&meta.block_id.hash[..])?;
                }
            }
            txn.open_table(PARTS)?
                .retain_in(..(retain, 0), |_, _| false)?;
            delete_below(txn, SEEN_COMMITS, retain)?;
            delete_below(txn, RESULTS, retain)?;

            // The first height from which evidence would still be valid.
            let limits = &state.consensus_params.evidence;
            let mut keep = retain;
            for entry in metas.range(..retain)? {
                let (height, meta) = entry?;
                let time = parse_meta(meta.value())?.header.time;
                let age = state.last_block_time.unix_nanos() - time.unix_nanos();
                if age <= limits.max_age_nanos.into()
                    || state.last_block_height - height.value()
                        <= limits.max_age_num_blocks
                {
                    keep = height.value();
                    break;
                }
            }
            metas.retain_in(..keep, |_, _| false)?;
            delete_below(txn, COMMITS, keep)?;
            delete_below(txn, EXTENDED_COMMITS, keep)?;
            // Later heights are derived from the last entry before them.
            delete_before_last(txn, VALIDATORS, keep)?;
            delete_before_last(txn, PARAMS, keep)
        })
    }

    // Transactions

    fn read(&self) -> Result<ReadTransaction> {
        Ok(self.db.begin_read()?)
    }

    /// Runs `work` in one transaction: all of it is saved, or nothing.
    fn write(
        &self,
        work: impl FnOnce(&WriteTransaction) -> Result<()>,
    ) -> Result<()> {
        let txn = self.db.begin_write()?;
        work(&txn)?;
        Ok(txn.commit()?)
    }

    fn get<M, T>(
        &self,
        table: ByHeight,
        height: i64,
        what: &'static str,
    ) -> Result<Option<T>>
    where
        M: Message + Default,
        T: TryFrom<M>,
        T::Error: ToString,
    {
        let table = self.read()?.open_table(table)?;
        let value = table.get(height)?;
        value.map(|v| convert::<M, T>(what, v.value())).transpose()
    }
}

fn put(
    txn: &WriteTransaction,
    table: ByHeight,
    height: i64,
    message: &impl Message,
) -> Result<()> {
    txn.open_table(table)?
        .insert(height, &message.encode_to_vec()[..])?;
    Ok(())
}

fn put_validators(
    txn: &WriteTransaction,
    height: i64,
    set: &ValidatorSet,
) -> Result<()> {
    put(txn, VALIDATORS, height, &pb::ValidatorSet::from(set))
}

fn put_state(txn: &WriteTransaction, state: &State) -> Result<()> {
    let bytes = state_pb::State::from(state).encode_to_vec();
    txn.open_table(STATE)?.insert((), &bytes[..])?;
    Ok(())
}

fn delete_below(
    txn: &WriteTransaction,
    table: ByHeight,
    height: i64,
) -> Result<()> {
    txn.open_table(table)?.retain_in(..height, |_, _| false)?;
    Ok(())
}

/// Deletes the entries before the last one at or below `height`.
fn delete_before_last(
    txn: &WriteTransaction,
    table: ByHeight,
    height: i64,
) -> Result<()> {
    let last = {
        let table = txn.open_table(table)?;
        let last = table.range(..=height)?.next_back().transpose()?;
        last.map(|(key, _)| key.value())
    };
    match last {
        Some(last) => delete_below(txn, table, last),
        None => Ok(()),
    }
}

/// The height of the next block, or 0 before the genesis state is saved.
fn saved_next_height(txn: &ReadTransaction) -> Result<i64> {
    let table = txn.open_table(STATE)?;
    let state = table.get(())?;
    let state = state
        .map(|s| convert::<state_pb::State, State>("state", s.value()))
        .transpose()?;
    Ok(state.map_or(0, |s| next_height(&s)))
}

fn parse_meta(bytes: &[u8]) -> Result<BlockMeta> {
    convert::<pb::BlockMeta, _>("block meta", bytes)
}

fn decode<M: Message + Default>(what: &'static str, bytes: &[u8]) -> Result<M> {
    M::decode(bytes).map_err(|e| corrupt(what, e))
}

fn convert<M, T>(what: &'static str, bytes: &[u8]) -> Result<T>
where
    M: Message + Default,
    T: TryFrom<M>,
    T::Error: ToString,
{
    decode::<M>(what, bytes)?
        .try_into()
        .map_err(|e| corrupt(what, e))
}

fn corrupt(what: &'static str, reason: impl ToString) -> Error {
    Error::Corrupt {
        what,
        reason: reason.to_string(),
    }
}

#[cfg(test)]
#[path = "store_test.rs"]
mod tests;
