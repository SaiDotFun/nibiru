//! The order of Ethereum transactions in a proposed block
//! (`executableProposalChains` and `proposalHeap` in `app/prepare_proposal.go`).

use std::collections::{BTreeMap, BinaryHeap, HashMap};

use bytes::Bytes;
use nibiru_node_ante::eth_chain_id;
use nibiru_node_fees::{evm_priority, Accounts, U256};
use nibiru_node_types::KvRead;

use crate::evm::is_zero_gas;
use crate::Result;

/// Ordered by priority, then by who came first.
#[derive(PartialEq, Eq, PartialOrd, Ord)]
struct Head {
    priority: i64,
    arrival: std::cmp::Reverse<usize>,
    gas: u64,
    bytes: Bytes,
    sender: [u8; 20],
    nonce: u64,
}

/// The transactions that can run next, and those that wait for them.
pub(crate) struct Order {
    heads: BinaryHeap<Head>,
    senders: HashMap<[u8; 20], BTreeMap<u64, Head>>,
}

/// Groups transactions by sender, starting at the nonces in `state`.
pub(crate) fn order(
    state: &dyn KvRead,
    chain_id: &str,
    txs: &[Bytes],
) -> Result<Order> {
    let chain_id = U256::from(eth_chain_id(chain_id));
    let mut senders: HashMap<[u8; 20], BTreeMap<u64, Head>> = HashMap::new();
    for (i, bytes) in txs.iter().enumerate() {
        let decoded = nibiru_node_tx::decode(bytes)
            .and_then(|tx| tx.eth_msg())
            .and_then(|msg| msg.tx())
            .and_then(|tx| Ok((tx.sender(chain_id)?, tx)));
        let Ok((sender, tx)) = decoded else { continue };
        let priority = match is_zero_gas(state, tx.to.map(Into::into))? {
            true => 0,
            false => evm_priority(tx.gas_fee_cap, tx.gas_tip_cap),
        };
        let head = Head {
            priority,
            arrival: std::cmp::Reverse(i),
            gas: tx.gas_limit,
            bytes: bytes.clone(),
            sender,
            nonce: tx.nonce,
        };
        let nonces = senders.entry(sender).or_default();
        nonces.entry(tx.nonce).or_insert(head);
    }
    let mut heads = BinaryHeap::new();
    for (sender, nonces) in &mut senders {
        let account = Accounts::get(state, sender)?;
        let nonce = account.map_or(0, |a| a.base().sequence);
        heads.extend(nonces.remove(&nonce));
    }
    Ok(Order { heads, senders })
}

impl Order {
    /// Offers `take` each sender's transactions in the order of their nonces,
    /// and among senders the one that pays most. If `take` declines one, its
    /// sender's later ones cannot run either and are left out.
    pub fn offer(
        mut self,
        mut take: impl FnMut(&Bytes, u64) -> Result<bool>,
    ) -> Result<()> {
        while let Some(head) = self.heads.pop() {
            if !take(&head.bytes, head.gas)? {
                continue;
            }
            let waiting = self.senders.get_mut(&head.sender);
            let next = head.nonce.checked_add(1);
            let next = waiting.zip(next).and_then(|(w, n)| w.remove(&n));
            self.heads.extend(next);
        }
        Ok(())
    }
}

#[cfg(test)]
#[path = "evm_proposal_test.rs"]
mod tests;
