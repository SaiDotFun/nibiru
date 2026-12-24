//! What a block's transactions share, and the headers of past blocks.

use nibiru_bft_proto::types::{ConsensusParams, Header};
use nibiru_bft_types::{merkle::sha256, Time};
use nibiru_node_fees::TxGas;
use nibiru_node_store::store_key;
use nibiru_node_types::{BlockCtx, Error, KvRead, KvWrite, Result};
use nibiru_node_wasm_host::keys;
use nibiru_std::proto::cosmos::crypto::ed25519::PubKey;
use nibiru_std::proto::cosmos::staking::v1beta1::{
    BondStatus, Params, Validator,
};
use prost::Message;

/// The role of the staking contract.
pub(crate) const STAKING: &str = "x/staking";

const LAST_VALIDATOR_POWER: u8 = 0x11;
pub(crate) const VALIDATORS: u8 = 0x21;
const HISTORICAL_INFO: u8 = 0x50;
const PARAMS: u8 = 0x51;

/// x/staking's `HistoricalInfo`. Validators stay encoded, so they are written
/// back with the bytes they were read with.
#[derive(Clone, PartialEq, Message)]
struct HistoricalInfo {
    #[prost(message, optional, tag = "1")]
    header: Option<Header>,
    #[prost(bytes = "vec", repeated, tag = "2")]
    valset: Vec<Vec<u8>>,
}

fn staking_key(prefix: u8, rest: &[u8]) -> Vec<u8> {
    store_key("staking", &[&[prefix], rest].concat())
}

/// Where the parameters and validators are. The staking contract keeps the
/// module's keys and values in its own store. Headers stay in the module's.
pub(crate) fn staking_records(state: &dyn KvRead) -> Result<Vec<u8>> {
    Ok(match state.get(&keys::x_contract(STAKING))? {
        Some(contract) => keys::contract_store(&contract),
        None => store_key("staking", &[]),
    })
}

fn header_key(height: u64) -> Vec<u8> {
    staking_key(HISTORICAL_INFO, height.to_string().as_bytes())
}

fn corrupt(what: &str) -> impl FnOnce(prost::DecodeError) -> Error + '_ {
    move |e| Error::Store(format!("corrupt {what}: {e}"))
}

pub(crate) fn staking_params(state: &dyn KvRead) -> Result<Params> {
    let key = [staking_records(state)?, vec![PARAMS]].concat();
    let bytes = state.get(&key)?.unwrap_or_default();
    Params::decode(&bytes[..]).map_err(corrupt("staking parameters"))
}

pub(crate) fn set_staking_params(
    state: &mut dyn KvWrite,
    params: &Params,
) -> Result<()> {
    state.set(&staking_key(PARAMS, &[]), &params.encode_to_vec())
}

/// The header of a block that `state` still remembers.
pub fn header(state: &dyn KvRead, height: u64) -> Result<Option<Header>> {
    let Some(bytes) = state.get(&header_key(height))? else {
        return Ok(None);
    };
    let info = HistoricalInfo::decode(&bytes[..])
        .map_err(corrupt("historical info"))?;
    Ok(info.header)
}

/// Records the running block's header and drops the oldest ones, as x/staking's
/// `TrackHistoricalInfo` does at the start of each block.
pub(crate) fn track_header(
    state: &mut dyn KvWrite,
    header: &Header,
) -> Result<()> {
    let height = header.height as u64;
    let entries = u64::from(staking_params(&*state)?.historical_entries);
    let mut old = height.checked_sub(entries);
    while let Some(at) = old {
        if state.get(&header_key(at))?.is_none() {
            break;
        }
        state.delete(&header_key(at))?;
        old = at.checked_sub(1);
    }
    if entries == 0 {
        return Ok(());
    }
    let valset = last_validators(&*state)?;
    // Go always encodes these parts, even when they are empty.
    let mut header = header.clone();
    header.version.get_or_insert_with(Default::default);
    header.time.get_or_insert_with(|| Time::ZERO.into());
    let last_block = header.last_block_id.get_or_insert_with(Default::default);
    last_block
        .part_set_header
        .get_or_insert_with(Default::default);
    let info = HistoricalInfo {
        header: Some(header),
        valset,
    };
    state.set(&header_key(height), &info.encode_to_vec())
}

/// The bonded validators in the order of consensus: by power, then by address.
fn last_validators(state: &dyn KvRead) -> Result<Vec<Vec<u8>>> {
    let records = staking_records(state)?;
    let key = |prefix, rest: &[u8]| [&records, &[prefix][..], rest].concat();
    let start = key(LAST_VALIDATOR_POWER, &[]);
    let end = key(LAST_VALIDATOR_POWER + 1, &[]);
    let mut validators = vec![];
    for record in state.range(Some(&start), Some(&end), false)? {
        let (power_key, _) = record?;
        let bytes = state
            .get(&key(VALIDATORS, &power_key[start.len()..]))?
            .ok_or_else(|| {
                Error::Store("a bonded validator has no record".into())
            })?;
        let v = Validator::decode(&bytes[..]).map_err(corrupt("validator"))?;
        let tokens: u128 = v.tokens.parse().map_err(|_| {
            Error::Store(format!("corrupt validator tokens {}", v.tokens))
        })?;
        let bonded = v.status == BondStatus::Bonded as i32;
        let power = if bonded { tokens / 1_000_000 } else { 0 };
        let key = v.consensus_pubkey.unwrap_or_default();
        let key =
            PubKey::decode(&key.value[..]).map_err(corrupt("validator key"))?;
        let address = sha256(&key.key)[..20].to_vec();
        validators.push((std::cmp::Reverse(power), address, bytes));
    }
    validators.sort();
    Ok(validators.into_iter().map(|(_, _, bytes)| bytes).collect())
}

pub(crate) fn block_ctx(header: &Header) -> Result<BlockCtx> {
    let time = Time::try_from(header.time.clone())
        .map_err(|e| Error::Invalid(e.to_string()))?;
    Ok(BlockCtx {
        chain_id: String::from_utf8(header.chain_id.to_vec())
            .map_err(|_| Error::Invalid("the chain id is not UTF-8".into()))?,
        height: u64::try_from(header.height).map_err(|_| {
            Error::Invalid(format!("block height {}", header.height))
        })?,
        time_unix_nanos: i64::try_from(time.unix_nanos())
            .map_err(|_| Error::Invalid("block time is out of range".into()))?,
        proposer: header.proposer_address.to_vec(),
        last_commit_hash: header.last_commit_hash.to_vec(),
    })
}

fn consensus_key() -> Vec<u8> {
    store_key("consensus", b"Consensus")
}

pub(crate) fn consensus_params(
    state: &dyn KvRead,
) -> Result<Option<ConsensusParams>> {
    let bytes = state.get(&consensus_key())?;
    bytes
        .map(|b| {
            ConsensusParams::decode(&b[..])
                .map_err(corrupt("consensus parameters"))
        })
        .transpose()
}

pub(crate) fn set_consensus_params(
    state: &mut dyn KvWrite,
    params: &ConsensusParams,
) -> Result<()> {
    state.set(&consensus_key(), &params.encode_to_vec())
}

/// The block that transactions run in.
#[derive(Clone, Debug)]
pub(crate) struct Env {
    pub ctx: BlockCtx,
    /// `block.max_gas` of the consensus parameters; -1 is no limit.
    pub max_gas: i64,
    /// Height of the last committed block.
    pub last_committed: u64,
    /// Gas used by the block's transactions so far.
    pub gas: TxGas,
    pub evm: crate::evm::EvmBlock,
}

impl Env {
    pub fn new(
        state: &dyn KvRead,
        ctx: BlockCtx,
        last_committed: u64,
    ) -> Result<Self> {
        let max_gas = consensus_params(state)?
            .and_then(|p| p.block)
            .map_or(-1, |b| b.max_gas);
        let gas = match u64::try_from(max_gas) {
            Ok(limit) if limit > 0 => TxGas::finite(limit),
            _ => TxGas::unbounded(u64::MAX),
        };
        Ok(Self {
            ctx,
            max_gas,
            last_committed,
            gas,
            evm: Default::default(),
        })
    }
}

#[cfg(test)]
mod tests {
    use nibiru_node_types::MemStore;

    use super::*;
    use crate::go_block_test::recorded_state;

    #[test]
    fn headers_are_the_same_with_the_staking_contract() {
        let mut native = MemStore::default();
        let mut contract = MemStore::default();
        let address = [7; 32];
        let role = keys::x_contract(STAKING);
        contract.set(&role, &address).unwrap();
        let store = store_key("staking", &[]);
        for (key, value) in recorded_state() {
            native.set(&key, &value).unwrap();
            // The contract has the module's records under the same keys.
            let moved = key.strip_prefix(&store[..]).map(|rest| {
                [&keys::contract_store(&address)[..], rest].concat()
            });
            contract.set(&moved.unwrap_or(key), &value).unwrap();
        }
        assert!(!last_validators(&native).unwrap().is_empty());
        let header = Header {
            height: 1_000,
            ..Default::default()
        };
        track_header(&mut native, &header).unwrap();
        track_header(&mut contract, &header).unwrap();
        let info = |state: &MemStore| state.get(&header_key(1_000)).unwrap();
        assert!(info(&native).is_some());
        assert_eq!(info(&contract), info(&native));
    }
}
