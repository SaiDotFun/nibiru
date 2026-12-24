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
        let mut dropped = 0;
        let block = loop {
            if let Some(block) = self.ahead.take() {
                break block;
            }
            match self.blocks.recv().await {
                Ok(block) => break block,
                Err(RecvError::Lagged(count)) => dropped += count as i64,
                Err(RecvError::Closed) => return None,
            }
        };
        let height = block.block.header.height;
        // The channel may have dropped blocks before the first one arrived.
        let next = self.next.unwrap_or(height - dropped);
        let block = match next < height {
            true => {
                self.ahead = Some(block);
                self.read(next).await?
            }
            false => block,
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

#[cfg(test)]
mod tests {
    use super::*;
    use crate::go_node::tests::GoProcess;
    use crate::GoNode;

    /// Needs `go`.
    #[tokio::test]
    async fn reads_the_blocks_that_the_channel_dropped() {
        let node = Arc::new(GoNode::connect(&GoProcess::shared().url).unwrap());
        let (sender, receiver) = broadcast::channel(2);
        let mut blocks = Blocks {
            node,
            blocks: receiver,
            next: None,
            ahead: None,
        };
        let mut all = Vec::new();
        for height in 1..=5 {
            all.push(blocks.read(height).await.unwrap());
        }
        // Before the first read, and again after it.
        for (range, expected) in [(0..4, 1..=4), (4..5, 5..=5)] {
            for block in &all[range] {
                assert!(sender.send(block.clone()).is_ok());
            }
            for height in expected {
                let block = blocks.next().await.unwrap();
                assert_eq!(block.block.header.height, height);
                assert_eq!(block.id, all[height as usize - 1].id);
            }
        }
        drop(sender);
        assert!(blocks.next().await.is_none());
    }
}
