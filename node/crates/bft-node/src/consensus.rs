use std::sync::Arc;

use nibiru_bft::BoxError;
use nibiru_bft_reactor::Executor as Driven;
use nibiru_bft_state::{Executor, Store};
use nibiru_bft_types::*;

/// Gives the consensus thread the block executor, the store, and the state
/// that they are at.
pub struct Execution {
    pub executor: Arc<Executor>,
    pub store: Arc<Store>,
    pub state: State,
}

type Result<T> = std::result::Result<T, BoxError>;

impl Driven for Execution {
    fn create_proposal(
        &mut self,
        height: i64,
        last_commit: Option<&ExtendedCommit>,
        proposer: &Address,
    ) -> Result<Block> {
        let block = self.executor.create_proposal(
            &self.state,
            last_commit,
            proposer.clone(),
        )?;
        if block.header.height != height {
            let ours = block.header.height;
            return Err(format!(
                "consensus is at {height}, the state at {ours}"
            )
            .into());
        }
        Ok(block)
    }

    fn validate(&mut self, block: &Block) -> Result<()> {
        Ok(self.executor.validate(&self.state, block, true)?)
    }

    fn process_proposal(&mut self, block: &Block) -> Result<bool> {
        Ok(self.executor.process_proposal(&self.state, block)?)
    }

    fn extend_vote(&mut self, vote: &Vote, block: &Block) -> Result<Bytes> {
        Ok(self.executor.extend_vote(&self.state, vote, block)?)
    }

    fn verify_vote_extension(&mut self, vote: &Vote) -> Result<bool> {
        Ok(self.executor.verify_vote_extension(vote)?)
    }

    fn save_block(
        &mut self,
        block: &Block,
        parts: &PartSet,
        seen_commit: &ExtendedCommit,
    ) -> Result<()> {
        let height = block.header.height;
        if self.store.height()? >= height {
            return Ok(());
        }
        let extensions =
            self.state.consensus_params.vote_extensions_enabled(height);
        Ok(self
            .store
            .save_block(block, parts, seen_commit, extensions)?)
    }

    fn apply(&mut self, id: &BlockId, block: &Block) -> Result<State> {
        let block = Arc::new(block.clone());
        self.state = self.executor.apply(&self.state, id.clone(), block)?;
        Ok(self.state.clone())
    }
}
