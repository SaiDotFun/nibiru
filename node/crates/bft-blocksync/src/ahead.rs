use std::collections::BTreeMap;
use std::sync::Arc;

use nibiru_bft_types::{BlockId, Hash, PartSet, State, ValidatorSet};
use tokio::sync::oneshot;

use crate::follow::Downloaded;

/// Each block here is held twice, as itself and in parts.
const MOST: usize = 16;

/// Checks the commits of blocks that wait for their turn, one on each core.
///
/// This only saves time. A result counts for the same two blocks and the same
/// validators. Without one, the block is checked when its turn comes, and only
/// that check can blame a peer.
pub(crate) struct Ahead {
    chain_id: Arc<str>,
    /// The validators of the coming blocks, as far as they are decided.
    validators: Vec<(Hash, Arc<ValidatorSet>)>,
    /// What [`State::last_height_validators_changed`] was for `validators`.
    changed: i64,
    checks: BTreeMap<i64, Check>,
    cores: usize,
}

pub(crate) struct Check {
    first: Arc<Downloaded>,
    next: Arc<Downloaded>,
    /// The hash of the validators that signed.
    pub by: Hash,
    /// Closes without a value if the check fails.
    pub result: oneshot::Receiver<Decided>,
}

/// A block that over two thirds of the validators signed.
pub(crate) struct Decided {
    pub id: BlockId,
    pub parts: PartSet,
}

impl Ahead {
    pub fn new(state: &State) -> Self {
        let cores = std::thread::available_parallelism();
        let mut ahead = Self {
            chain_id: state.chain_id.as_str().into(),
            validators: Vec::new(),
            changed: -1,
            checks: BTreeMap::new(),
            cores: cores.map_or(1, |n| n.get()).min(MOST),
        };
        ahead.applied(state);
        ahead
    }

    /// How many blocks after the one being applied to check.
    pub fn blocks(&self) -> usize {
        self.cores
    }

    /// Learns the validators from the state after a block.
    pub fn applied(&mut self, state: &State) {
        if state.last_height_validators_changed != self.changed {
            self.changed = state.last_height_validators_changed;
            self.validators = [&state.validators, &state.next_validators]
                .map(|set| (set.hash(), Arc::new(set.clone())))
                .into();
        }
    }

    /// Checks `first`, unless that is running or done, or its validators are
    /// not known yet.
    pub fn start(&mut self, first: &Arc<Downloaded>, next: &Arc<Downloaded>) {
        let header = &first.block.header;
        let known = self.checks.get(&header.height);
        if known.is_some_and(|check| check.is_for(first, next)) {
            return;
        }
        let by = &header.validators_hash;
        let Some((by, validators)) =
            self.validators.iter().find(|(hash, _)| hash == by)
        else {
            return;
        };
        let (done, result) = oneshot::channel();
        let check = Check {
            first: first.clone(),
            next: next.clone(),
            by: by.clone(),
            result,
        };
        self.checks.insert(header.height, check);
        let (first, next) = (first.clone(), next.clone());
        let (chain_id, validators) = (self.chain_id.clone(), validators.clone());
        tokio::task::spawn_blocking(move || {
            // The other end is gone if a block was fetched again.
            if !done.is_closed() {
                if let Ok(decided) =
                    decide(&chain_id, &validators, &first, &next)
                {
                    let _ = done.send(decided);
                }
            }
        });
    }

    /// The check of `first`, whose turn has come.
    pub fn take(
        &mut self,
        first: &Arc<Downloaded>,
        next: &Arc<Downloaded>,
    ) -> Option<Check> {
        let check = self.checks.remove(&first.block.header.height)?;
        check.is_for(first, next).then_some(check)
    }
}

impl Check {
    fn is_for(&self, first: &Arc<Downloaded>, next: &Arc<Downloaded>) -> bool {
        Arc::ptr_eq(&self.first, first) && Arc::ptr_eq(&self.next, next)
    }
}

/// Why a block is not decided, and whose fault it is.
pub(crate) struct Refused {
    /// The sender of the next block, not of the block itself.
    pub by_next: bool,
    pub reason: String,
}

/// Whether `validators` decided the block `first`. If not, a peer is to blame.
pub(crate) fn decide(
    chain_id: &str,
    validators: &ValidatorSet,
    first: &Downloaded,
    next: &Downloaded,
) -> Result<Decided, Refused> {
    let Downloaded { block, commit } = first;
    let height = block.header.height;
    let parts = block.part_set();
    let id = BlockId {
        hash: block.hash(),
        parts: parts.header().clone(),
    };
    // Every signature, because the commit is stored and served to others.
    let last_commit = &next.block.last_commit;
    let check = |id| validators.verify_commit(chain_id, id, height, last_commit);
    check(&id).map_err(|err| Refused {
        // A good commit for another block means that this block is the wrong one.
        by_next: check(&last_commit.block_id).is_err(),
        reason: err.to_string(),
    })?;
    if let Some(commit) = commit {
        let check =
            validators.verify_extended_commit(chain_id, &id, height, commit);
        check.map_err(|err| Refused {
            by_next: false,
            reason: err.to_string(),
        })?;
    }
    Ok(Decided { id, parts })
}
