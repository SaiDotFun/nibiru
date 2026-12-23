//! Makes the blocks of a localnet that has this node as its only validator.
// shortcut: no other validator can join, until team B's consensus engine takes
// the place of this module.

use std::sync::mpsc::{Receiver, RecvTimeoutError};
use std::sync::Arc;
use std::time::{Duration, SystemTime};

use nibiru_bft::EvidencePool;
use nibiru_bft_crypto::PrivateKey;
use nibiru_bft_state::{Executor, Store};
use nibiru_bft_types::*;

use crate::Result;

/// Fails unless the chain is one of `nibiru-localnet-N`. This module signs
/// blocks without what protects a validator from signing twice, and a follower
/// has only been tried on localnets.
pub fn check_localnet(chain_id: &str) -> Result<()> {
    let number = chain_id.strip_prefix("nibiru-localnet-").unwrap_or("");
    if number.is_empty() || !number.bytes().all(|b| b.is_ascii_digit()) {
        return Err(format!(
            "chain ID {chain_id:?}: this program runs only for a chain ID like \
             nibiru-localnet-0"
        )
        .into());
    }
    Ok(())
}

pub struct Solo {
    executor: Arc<Executor>,
    store: Arc<Store>,
    state: State,
    key: PrivateKey,
    /// The commit of the last block.
    last: Option<ExtendedCommit>,
}

impl Solo {
    /// `state` is the one after the last stored block.
    pub fn new(
        executor: Arc<Executor>,
        store: Arc<Store>,
        state: State,
        key: PrivateKey,
    ) -> Result<Self> {
        check_localnet(&state.chain_id)?;
        let last = match state.last_block_height {
            0 => None,
            height => Some(
                store
                    .seen_commit(height)?
                    .ok_or(format!("block {height} has no commit"))?
                    .into(),
            ),
        };
        let solo = Self {
            executor,
            store,
            state,
            key,
            last,
        };
        solo.address()?;
        Ok(solo)
    }

    /// Makes blocks until the sender of `stop` is gone. An error means that the
    /// node cannot go on.
    pub fn run(mut self, stop: Receiver<()>, wait: Duration) -> Result<()> {
        loop {
            self.make_block()?;
            let wait = self
                .state
                .next_block_commit_wait_millis
                .map_or(wait, Duration::from_millis);
            if stop.recv_timeout(wait) != Err(RecvTimeoutError::Timeout) {
                return Ok(());
            }
        }
    }

    /// The address of the validator, which must be the only one.
    fn address(&self) -> Result<Address> {
        match self.state.validators.validators() {
            [only] if only.pub_key == self.key.public() => {
                Ok(only.address.clone())
            }
            _ => Err("the key in priv_validator_key.json is not that of the \
                      only validator"
                .into()),
        }
    }

    fn make_block(&mut self) -> Result<()> {
        let validator = self.address()?;
        let (executor, state) = (&self.executor, &self.state);
        let block = executor.create_proposal(
            state,
            self.last.as_ref(),
            validator.clone(),
        )?;
        executor.validate(state, &block, true)?;
        if !executor.process_proposal(state, &block)? {
            return Err(format!(
                "the application refuses its own block {}",
                block.header.height
            )
            .into());
        }

        let parts = block.part_set();
        let id = BlockId {
            hash: block.hash(),
            parts: parts.header().clone(),
        };
        // The vote's time is the time of the next block, which must be later
        // than this one also when the clock was set back.
        let now = SystemTime::UNIX_EPOCH.elapsed()?.as_nanos();
        let time = now.max(block.header.time.unix_nanos() as u128 + 1_000_000);
        let mut vote = Vote {
            vote_type: VoteType::Precommit,
            height: block.header.height,
            round: 0,
            block_id: id.clone(),
            timestamp: Time::from_unix_nanos(i64::try_from(time)?),
            validator_address: validator,
            validator_index: 0,
            signature: Bytes::new(),
            extension: Bytes::new(),
            extension_signature: Bytes::new(),
        };
        let signature = self.key.sign(&vote.sign_bytes(&state.chain_id));
        vote.signature = Bytes::copy_from_slice(&signature);
        let seen = ExtendedCommit::from(Commit {
            height: vote.height,
            round: 0,
            block_id: id.clone(),
            signatures: vec![vote.commit_sig()],
        });
        self.store.save_block(&block, &parts, &seen, false)?;
        self.state = executor.apply(state, id, Arc::new(block))?;
        self.last = Some(seen);
        Ok(())
    }
}

/// One validator that votes once has nothing to report.
pub struct NoEvidence;

impl EvidencePool for NoEvidence {
    fn pending(&self, _: i64) -> (Vec<Evidence>, i64) {
        (Vec::new(), 0)
    }
    fn check(&self, evidence: &[Evidence]) -> nibiru_bft::Result<()> {
        match evidence {
            [] => Ok(()),
            _ => Err("this node takes no evidence".into()),
        }
    }
    fn update(&self, _: &State, _: &[Evidence]) {}
    fn report_conflicting_votes(&self, _: Vote, _: Vote) {}
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn makes_blocks_only_for_a_localnet() {
        for chain in ["nibiru-localnet-0", "nibiru-localnet-12"] {
            check_localnet(chain).unwrap();
        }
        for chain in [
            "cataclysm-1",
            "nibiru-testnet-2",
            "nibiru-localnet-",
            "nibiru-localnet-1a",
            "my-nibiru-localnet-1",
            "",
        ] {
            check_localnet(chain).unwrap_err();
        }
    }
}
