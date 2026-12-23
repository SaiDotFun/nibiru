use std::collections::{BTreeMap, HashMap};

use nibiru_node_fees::{sdk, Result};
use nibiru_node_tx::EthAddress;

/// SHA-256 of the transaction bytes.
pub type TxKey = [u8; 32];

/// How many nonces one account may hold in the mempool, starting at its
/// committed nonce.
pub const MAX_PENDING_TXS_PER_SENDER: u64 = 8;

/// The nonce slots that this node's mempool holds for EVM senders. A slot is
/// taken by the first transaction with that nonce and cannot be replaced.
#[derive(Debug, Default)]
pub struct EvmMempool {
    by_sender: HashMap<EthAddress, BTreeMap<u64, TxKey>>,
    by_tx: HashMap<TxKey, (EthAddress, u64)>,
}

impl EvmMempool {
    /// Whether `insert` would accept the transaction.
    pub fn check_new(
        &self,
        tx: &TxKey,
        sender: &EthAddress,
        nonce: u64,
    ) -> Result<()> {
        let Some(slots) = self.by_sender.get(sender) else {
            return Ok(());
        };
        let sender = hex(sender);
        match slots.get(&nonce) {
            Some(held) if held == tx => Ok(()),
            Some(_) => Err(sdk::internal(format!(
                "EVM mempool nonce slot already occupied: sender {sender}, nonce {nonce}"
            ))),
            None if slots.len() as u64 >= MAX_PENDING_TXS_PER_SENDER => {
                Err(sdk::internal(format!(
                    "EVM mempool sender slot limit reached: sender {sender}, limit \
                     {MAX_PENDING_TXS_PER_SENDER}"
                )))
            }
            None => Ok(()),
        }
    }

    /// Whether the transaction still holds its slot and every nonce from the
    /// committed one up to it is held too.
    pub fn check_recheck(
        &self,
        tx: &TxKey,
        sender: &EthAddress,
        state_nonce: u64,
        nonce: u64,
    ) -> Result<()> {
        let slots = self.by_sender.get(sender);
        let sender = hex(sender);
        let gap = |what: String| {
            Err(sdk::internal(format!(
                "EVM mempool state nonce chain is incomplete: sender {sender}{what}"
            )))
        };
        let Some(slots) = slots else {
            return gap(" has no live slots".into());
        };
        if slots.get(&nonce) != Some(tx) {
            return Err(sdk::internal(format!(
                "EVM mempool transaction does not own nonce slot: sender {sender}, nonce {nonce}"
            )));
        }
        if nonce < state_nonce {
            return gap(format!(
                ", state nonce {state_nonce}, transaction nonce {nonce}"
            ));
        }
        match (state_nonce..nonce).find(|n| !slots.contains_key(n)) {
            Some(n) => gap(format!(
                ", missing nonce {n} before transaction nonce {nonce}"
            )),
            None => Ok(()),
        }
    }

    /// Takes the slot of a transaction that passed `Mode::Check`.
    pub fn insert(
        &mut self,
        tx: TxKey,
        sender: EthAddress,
        nonce: u64,
    ) -> Result<()> {
        self.check_new(&tx, &sender, nonce)?;
        if self
            .by_tx
            .get(&tx)
            .is_some_and(|slot| *slot != (sender, nonce))
        {
            return Err(sdk::internal(
                "EVM mempool transaction does not own nonce slot: transaction key is in use",
            ));
        }
        self.by_sender.entry(sender).or_default().insert(nonce, tx);
        self.by_tx.insert(tx, (sender, nonce));
        Ok(())
    }

    /// Frees the slot when the transaction leaves the mempool.
    pub fn remove(&mut self, tx: &TxKey) {
        let Some((sender, nonce)) = self.by_tx.remove(tx) else {
            return;
        };
        if let Some(slots) = self.by_sender.get_mut(&sender) {
            slots.remove(&nonce);
            if slots.is_empty() {
                self.by_sender.remove(&sender);
            }
        }
    }
}

fn hex(address: &EthAddress) -> String {
    crate::keys::eth_address_text(address)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn slots_are_owned_limited_and_freed() {
        let (mut pool, a) = (EvmMempool::default(), [1; 20]);
        for n in 0..MAX_PENDING_TXS_PER_SENDER {
            pool.insert([n as u8; 32], a, n).unwrap();
        }
        assert!(
            pool.check_new(&[0; 32], &a, 0).is_ok(),
            "the owner may resubmit"
        );
        assert!(pool.check_new(&[99; 32], &a, 0).is_err(), "no replacement");
        assert!(pool.check_new(&[99; 32], &a, 8).is_err(), "limit");
        assert!(pool.check_new(&[99; 32], &[2; 20], 0).is_ok());

        assert!(pool.check_recheck(&[3; 32], &a, 0, 3).is_ok());
        assert!(
            pool.check_recheck(&[3; 32], &a, 4, 3).is_err(),
            "already used"
        );
        assert!(
            pool.check_recheck(&[9; 32], &a, 0, 3).is_err(),
            "not the owner"
        );
        pool.remove(&[1; 32]);
        assert!(pool.check_recheck(&[3; 32], &a, 0, 3).is_err(), "gap at 1");
        assert!(pool.check_recheck(&[3; 32], &a, 2, 3).is_ok());
        for n in 0..MAX_PENDING_TXS_PER_SENDER {
            pool.remove(&[n as u8; 32]);
        }
        assert!(pool.by_sender.is_empty() && pool.by_tx.is_empty());
    }
}
