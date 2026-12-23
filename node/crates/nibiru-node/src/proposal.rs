//! Chooses the transactions of a proposed block, as in `app/prepare_proposal.go`
//! and `app/proposal_lanes.go`.
//!
//! A block starts with calls to the Sai oracle, then has the other zero-gas
//! transactions, then Ethereum transactions, then the rest in mempool order. The first two lanes together
//! get a quarter of the block's bytes, so they cannot crowd out the rest.

use std::collections::HashMap;
use std::panic::{catch_unwind, AssertUnwindSafe};

use bytes::Bytes;
use nibiru_node_ante::Mode;
use nibiru_node_fees::{bech32_address, TxGas};
use nibiru_node_store::{store_key, Overlay};
use nibiru_node_tx::{message_signers, DecodedTx};
use nibiru_node_types::{BlockCtx, KvRead, KvWrite};
use nibiru_node_wasm_host::{
    decode_address, encode_address, proto::MsgExecuteContract, Ctx, State,
};
use nibiru_std::proto::nibiru::sudo::ZeroGasActors;
use prost::Message;
use serde::{de::IgnoredAny, Deserialize};

use crate::block::Env;
use crate::modules::Modules;
use crate::tx::Progress;
use crate::{Error, Result};

const EXECUTE_CONTRACT: &str = "/cosmwasm.wasm.v1.MsgExecuteContract";
const ORACLE_QUERY_GAS: u64 = 1_000_000;

#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
enum Lane {
    Oracle,
    ZeroGas,
    Default,
}

struct Candidate {
    bytes: Bytes,
    gas: u64,
    lane: Lane,
    signers: Vec<Vec<u8>>,
}

/// How much of a block is taken.
struct Room {
    left: u64,
}

impl Room {
    fn new(limit: i64) -> Self {
        Self {
            left: u64::try_from(limit).unwrap_or(u64::MAX),
        }
    }

    fn fits(&self, size: u64) -> bool {
        size <= self.left
    }
}

impl Modules {
    /// The transactions to propose, in order. `state` is the last block's and
    /// collects what the chosen transactions' checks write.
    pub fn choose_txs(
        &self,
        env: &Env,
        state: &mut dyn KvWrite,
        txs: Vec<Bytes>,
        max_tx_bytes: i64,
    ) -> Result<Vec<Bytes>> {
        let actors = crate::evm::zero_gas_actors(&*state)?;
        let oracle = self.sai_oracle(&env.ctx, &*state);
        let (ethereum, txs): (Vec<_>, Vec<_>) =
            txs.into_iter().partition(|bytes| {
                nibiru_node_tx::decode(bytes).is_ok_and(|tx| tx.is_eth())
            });
        let mut candidates: Vec<_> = txs
            .into_iter()
            .filter_map(|bytes| candidate(bytes, &actors, oracle.as_deref()))
            .collect();
        promote(&mut candidates);
        // Stable, so transactions keep their order within a lane.
        candidates.sort_by_key(|c| c.lane);

        let (mut bytes, mut gas) =
            (Room::new(max_tx_bytes), Room::new(env.max_gas));
        let mut priority = Room {
            left: bytes.left / 4,
        };
        let mut chosen = vec![];
        let mut take = |state: &mut dyn KvWrite, tx: &Bytes, wanted, first| {
            let size = tx_size(tx);
            if !bytes.fits(size)
                || !gas.fits(wanted)
                || (first && !priority.fits(size))
                || !self.admits(env, state, tx)?
            {
                return Ok(false);
            }
            bytes.left -= size;
            gas.left -= wanted;
            if first {
                priority.left -= size;
            }
            chosen.push(tx.clone());
            Ok(true)
        };
        let rest = candidates.partition_point(|c| c.lane != Lane::Default);
        for c in &candidates[..rest] {
            take(state, &c.bytes, c.gas, true)?;
        }
        let chain_id = &env.ctx.chain_id;
        let order = crate::evm_proposal::order(&*state, chain_id, &ethereum)?;
        order.offer(|tx, gas| take(state, tx, gas, false))?;
        for c in &candidates[rest..] {
            take(state, &c.bytes, c.gas, false)?;
        }
        Ok(chosen)
    }

    /// Whether every transaction of a proposed block passes the checks and
    /// their declared gas fits.
    pub fn accepts(
        &self,
        env: &Env,
        state: &mut dyn KvWrite,
        txs: &[Bytes],
    ) -> Result<bool> {
        let mut gas = 0u64;
        for bytes in txs {
            if !self.admits(env, state, bytes)? {
                return Ok(false);
            }
            let declared =
                nibiru_node_tx::decode(bytes).map_or(0, |tx| declared_gas(&tx));
            gas = gas.saturating_add(declared);
            if env.max_gas > 0 && gas > env.max_gas as u64 {
                return Ok(false);
            }
        }
        Ok(true)
    }

    /// Runs the checks that the transaction meets in its block. Their writes
    /// stay in `state`, so later transactions see new sequences and balances.
    /// An error is a fault of this node, never of the transaction.
    fn admits(
        &self,
        env: &Env,
        state: &mut dyn KvWrite,
        bytes: &[u8],
    ) -> Result<bool> {
        let run = || {
            self.admit(env, state, Mode::Deliver, bytes, &mut Progress::new())
        };
        match catch_unwind(AssertUnwindSafe(run)) {
            Ok(Err(Error::Node(fault))) => Err(Error::Node(fault)),
            admitted => Ok(admitted.is_ok_and(|a| a.is_ok())),
        }
    }

    /// The Sai oracle's address, as the chain's x-oracle adapter reports it.
    fn sai_oracle(&self, ctx: &BlockCtx, state: &dyn KvRead) -> Option<String> {
        #[derive(Deserialize)]
        struct AdapterConfig {
            mode: AdapterMode,
        }
        #[derive(Deserialize)]
        struct AdapterMode {
            proxy: Option<Proxy>,
        }
        #[derive(Deserialize)]
        struct Proxy {
            sai_oracle_addr: String,
        }
        let adapter = state.get(&store_key("evm", b"\x09x-oracle\0")).ok()??;
        let run = &mut State {
            store: &mut Overlay::new(state),
            gas: &mut TxGas::finite(ORACLE_QUERY_GAS),
            events: &mut vec![],
        };
        let query = br#"{"config":{}}"#;
        let answer = self
            .wasm
            .query_smart(&Ctx::new(ctx), run, &adapter, query)
            .ok()?;
        let config: AdapterConfig = serde_json::from_slice(&answer).ok()?;
        let oracle = decode_address(&config.mode.proxy?.sai_oracle_addr).ok()?;
        Some(encode_address(&oracle))
    }
}

/// The bytes a transaction takes in a block: one protobuf list entry.
fn tx_size(tx: &Bytes) -> u64 {
    (1 + prost::length_delimiter_len(tx.len()) + tx.len()) as u64
}

/// `None` for bytes that no block may hold.
fn candidate(
    bytes: Bytes,
    actors: &ZeroGasActors,
    oracle: Option<&str>,
) -> Option<Candidate> {
    let tx = nibiru_node_tx::decode(&bytes).ok()?;
    let signers = tx.signers().ok()?;
    let lane = lane(&tx, &signers, actors, oracle);
    Some(Candidate {
        bytes,
        gas: declared_gas(&tx),
        lane,
        signers,
    })
}

fn declared_gas(tx: &DecodedTx) -> u64 {
    tx.fee.as_ref().map_or(0, |fee| fee.gas_limit)
}

fn lane(
    tx: &DecodedTx,
    signers: &[Vec<u8>],
    actors: &ZeroGasActors,
    oracle: Option<&str>,
) -> Lane {
    let calls: Option<Vec<_>> = tx
        .messages
        .iter()
        .map(|m| {
            let is_call = m.type_url == EXECUTE_CONTRACT;
            is_call
                .then(|| MsgExecuteContract::decode(&m.value[..]).ok())
                .flatten()
        })
        .collect();
    let sender = tx
        .messages
        .first()
        .and_then(|m| message_signers(m).ok()?.into_iter().next());
    let (Some(calls), Some(sender)) = (calls, sender) else {
        return Lane::Default;
    };
    let is_listed = |contract: &[u8]| {
        actors.contracts.iter().any(|a| a.as_bytes() == contract)
    };
    if !actors.senders.contains(&bech32_address(&sender))
        || !calls.iter().all(|c| is_listed(&c.contract))
    {
        return Lane::Default;
    }
    let is_oracle_call = |c: &MsgExecuteContract| match oracle {
        Some(oracle) => c.contract == oracle.as_bytes(),
        None => is_price_write(&c.msg),
    };
    // With a second signer, that account's earlier transactions would be moved
    // to the front of the block as well.
    if signers == [sender] && calls.iter().all(is_oracle_call) {
        Lane::Oracle
    } else {
        Lane::ZeroGas
    }
}

/// Recognizes an oracle call by its message on a chain that names no oracle.
fn is_price_write(msg: &[u8]) -> bool {
    /// Reads an object with exactly one key, which is one of these.
    #[derive(Deserialize)]
    #[serde(rename_all = "snake_case")]
    enum PriceWrite {
        SetPrices(IgnoredAny),
        SetPrice(IgnoredAny),
    }
    matches!(
        serde_json::from_slice(msg),
        Ok(PriceWrite::SetPrices(_) | PriceWrite::SetPrice(_))
    )
}

/// Moves each transaction up to the first lane that a later one with the same
/// signer has. A signer's sequences then stay in order.
fn promote(candidates: &mut [Candidate]) {
    let mut later: HashMap<Vec<u8>, Lane> = HashMap::new();
    for c in candidates.iter_mut().rev() {
        let first = c.signers.iter().filter_map(|s| later.get(s)).min();
        c.lane = c.lane.min(first.copied().unwrap_or(Lane::Default));
        later.extend(c.signers.iter().map(|s| (s.clone(), c.lane)));
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn earlier_transactions_of_a_signer_move_up_with_its_later_ones() {
        use Lane::*;
        let c = |lane, signers: &[u8]| Candidate {
            bytes: Bytes::new(),
            gas: 0,
            lane,
            signers: signers.iter().map(|s| vec![*s]).collect(),
        };
        // 1 feeds the oracle after a plain transaction. 2 signed that one too,
        // so its own earlier transaction moves up as well. 3 stays.
        let mut txs = [
            c(Default, &[2]),
            c(Default, &[3]),
            c(Default, &[1, 2]),
            c(Oracle, &[1]),
            c(Default, &[1]),
        ];
        promote(&mut txs);
        assert_eq!(
            txs.map(|c| c.lane),
            [Oracle, Default, Oracle, Oracle, Default]
        );
    }

    #[test]
    fn price_writes_have_one_known_key() {
        assert!(is_price_write(br#"{"set_prices":{"prices":[]}}"#));
        assert!(is_price_write(br#" {"set_price":1} "#));
        assert!(!is_price_write(br#"{"set_price":1,"set_price":2}"#));
        for other in [
            &br#"{"set_price":1,"x":2}"#[..],
            b"{}",
            b"[]",
            br#"{"set_price":1}x"#,
            b"",
        ] {
            assert!(!is_price_write(other));
        }
    }
}
