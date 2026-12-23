use std::sync::Arc;

use nibiru_bft_state::CommittedBlock;
use tokio::sync::broadcast::{self, error::RecvError};

use crate::ChainBackend;

/// Every committed block in order. Reads the blocks from the node that its
/// channel dropped because this reader was slow.
pub struct Blocks {
    node: Arc<dyn ChainBackend>,
    blocks: broadcast::Receiver<Arc<CommittedBlock>>,
    /// Set once a block has arrived.
    next: Option<i64>,
    /// A block that arrived after a gap.
    ahead: Option<Arc<CommittedBlock>>,
}

impl Blocks {
    /// Starts with the next block.
    pub fn new(node: Arc<dyn ChainBackend>) -> Self {
        Self {
            blocks: node.subscribe(),
            node,
            next: None,
            ahead: None,
        }
    }

    /// `None` once the node stops, or if a missed block is gone.
    pub async fn next(&mut self) -> Option<Arc<CommittedBlock>> {
        let block = loop {
            if let Some(block) = self.ahead.take() {
                break block;
            }
            match self.blocks.recv().await {
                Ok(block) => break block,
                Err(RecvError::Lagged(_)) => continue,
                Err(RecvError::Closed) => return None,
            }
        };
        let height = block.block.header.height;
        let missed = self.next.filter(|next| *next < height);
        let block = match missed {
            Some(missed) => {
                self.ahead = Some(block);
                self.read(missed).await?
            }
            None => block,
        };
        self.next = Some(block.block.header.height + 1);
        Some(block)
    }

    async fn read(&self, height: i64) -> Option<Arc<CommittedBlock>> {
        let node = self.node.clone();
        let read = tokio::task::spawn_blocking(move || {
            let (id, block) = node.block(height).ok()??;
            let results = node.results(height).ok()??;
            Some(Arc::new(CommittedBlock {
                block: Arc::new(block),
                id,
                results,
            }))
        });
        read.await.ok().flatten()
    }
}
