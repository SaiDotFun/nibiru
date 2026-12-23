//! Ethereum transactions: JSON, canonical encoding, and the Cosmos
//! transaction that carries one.

use alloy_consensus::{Transaction as _, TxEnvelope};
use alloy_eips::eip2718::Decodable2718;
use alloy_primitives::{keccak256, Address, Bytes, B256, U256};
use nibiru_node_tx::{DecodedTx, EthTx, EthTxKind};
use nibiru_std::proto::cosmos::base::v1beta1::Coin;
use nibiru_std::proto::cosmos::tx::v1beta1::{AuthInfo, Fee, TxBody, TxRaw};
use nibiru_std::proto::eth::evm as pb;
use prost::Message as _;
use prost_types::Any;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use crate::error::{failed, Result};
use crate::rlp;

pub const MSG_ETHEREUM_TX: &str = "/eth.evm.v1.MsgEthereumTx";
const EXTENSION: &str = "/eth.evm.v1.ExtensionOptionsEthereumTx";
/// The least the chain charges per unit of gas: 1 unibi.
const BASE_FEE_WEI: u64 = 1_000_000_000_000;
const WEI_PER_UNIBI: u64 = 1_000_000_000_000;

pub fn hex_u64(n: u64) -> String {
    format!("{n:#x}")
}

/// Where a committed transaction is.
#[derive(Clone, Copy, Debug)]
pub struct Place {
    pub block_hash: B256,
    pub height: u64,
    pub index: u32,
}

pub fn type_id(tx: &EthTx) -> u8 {
    match tx.kind {
        EthTxKind::Legacy => 0,
        EthTxKind::AccessList => 1,
        EthTxKind::DynamicFee => 2,
    }
}

fn integer(be: &[u8]) -> String {
    format!("{:#x}", U256::try_from_be_slice(be).unwrap_or_default())
}

fn access_list(tx: &EthTx) -> Value {
    tx.access_list
        .iter()
        .map(|(address, keys)| {
            json!({
                "address": Address::new(*address),
                "storageKeys": keys.iter().map(|k| B256::new(*k)).collect::<Vec<_>>(),
            })
        })
        .collect()
}

/// The transaction object of `eth_getTransactionByHash`. A committed one
/// reports a gas price of zero, whatever it offered, because wallets add that
/// price to the balance they think the user needs.
pub fn tx_json(tx: &EthTx, chain_id: u64, place: Option<Place>) -> Value {
    let from = tx.sender(tx.chain_id).unwrap_or_default();
    let price = match place {
        Some(_) => U256::ZERO,
        None => tx.gas_fee_cap,
    };
    let mut out = json!({
        "blockHash": place.map(|p| p.block_hash),
        "blockNumber": place.map(|p| hex_u64(p.height)),
        "transactionIndex": place.map(|p| hex_u64(p.index.into())),
        "from": Address::new(from),
        "gas": hex_u64(tx.gas_limit),
        "gasPrice": price,
        "hash": B256::new(tx.hash),
        "input": Bytes::copy_from_slice(&tx.data),
        "nonce": hex_u64(tx.nonce),
        "to": tx.to.map(Address::new),
        "value": tx.value,
        "type": hex_u64(type_id(tx).into()),
        "chainId": hex_u64(chain_id),
        "v": integer(&tx.v),
        "r": integer(&tx.r),
        "s": integer(&tx.s),
    });
    if tx.kind != EthTxKind::Legacy {
        out["chainId"] = json!(tx.chain_id);
        out["accessList"] = access_list(tx);
    }
    if tx.kind == EthTxKind::DynamicFee {
        out["maxFeePerGas"] = json!(tx.gas_fee_cap);
        out["maxPriorityFeePerGas"] = json!(tx.gas_tip_cap);
    }
    out
}

/// geth's JSON for a transaction that is not signed yet.
pub fn unsigned_json(tx: &EthTx) -> Value {
    let mut out = json!({
        "type": hex_u64(type_id(tx).into()),
        "nonce": hex_u64(tx.nonce),
        "to": tx.to.map(Address::new),
        "gas": hex_u64(tx.gas_limit),
        "gasPrice": tx.gas_fee_cap,
        "maxPriorityFeePerGas": null,
        "maxFeePerGas": null,
        "value": tx.value,
        "input": Bytes::copy_from_slice(&tx.data),
        "v": "0x0",
        "r": "0x0",
        "s": "0x0",
        "hash": B256::new(tx.hash),
    });
    if tx.kind != EthTxKind::Legacy {
        out["chainId"] = json!(tx.chain_id);
        out["accessList"] = access_list(tx);
        out["yParity"] = json!("0x0");
    }
    if tx.kind == EthTxKind::DynamicFee {
        out["gasPrice"] = Value::Null;
        out["maxFeePerGas"] = json!(tx.gas_fee_cap);
        out["maxPriorityFeePerGas"] = json!(tx.gas_tip_cap);
    }
    out
}

/// Reads a signed transaction as `eth_sendRawTransaction` gets it.
pub fn decode_raw(raw: &[u8]) -> Result<EthTx> {
    let fail = |e: &str| failed(format!("transaction decoding failed: {e}"));
    if raw.first().is_some_and(|b| (3..0xc0).contains(b)) {
        return Err(fail("transaction type not supported"));
    }
    let mut rest = raw;
    let tx =
        TxEnvelope::decode_2718(&mut rest).map_err(|e| fail(&e.to_string()))?;
    if !rest.is_empty() {
        return Err(fail("trailing bytes"));
    }
    let kind = match &tx {
        TxEnvelope::Legacy(_) => EthTxKind::Legacy,
        TxEnvelope::Eip2930(_) => EthTxKind::AccessList,
        TxEnvelope::Eip1559(_) => EthTxKind::DynamicFee,
        _ => return Err(fail("transaction type not supported")),
    };
    let signature = tx.signature();
    let parity = u64::from(signature.v());
    let v = match (kind, tx.chain_id()) {
        (EthTxKind::Legacy, None) => U256::from(27 + parity),
        (EthTxKind::Legacy, Some(id)) => {
            U256::from(id) * U256::from(2) + U256::from(35 + parity)
        }
        _ => U256::from(parity),
    };
    let accesses = tx.access_list().map(|l| l.0.as_slice()).unwrap_or(&[]);
    let decoded = EthTx {
        kind,
        chain_id: U256::from(tx.chain_id().unwrap_or(0)),
        nonce: tx.nonce(),
        gas_limit: tx.gas_limit(),
        gas_fee_cap: U256::from(tx.max_fee_per_gas()),
        gas_tip_cap: U256::from(
            tx.max_priority_fee_per_gas()
                .unwrap_or_else(|| tx.max_fee_per_gas()),
        ),
        to: tx.to().map(|a| a.0 .0),
        value: tx.value(),
        data: tx.input().to_vec(),
        access_list: accesses
            .iter()
            .map(|t| {
                (t.address.0 .0, t.storage_keys.iter().map(|k| k.0).collect())
            })
            .collect(),
        v: v.to_be_bytes_trimmed_vec(),
        r: signature.r().to_be_bytes_trimmed_vec(),
        s: signature.s().to_be_bytes_trimmed_vec(),
        hash: tx.tx_hash().0,
    };
    Ok(decoded)
}

/// The Cosmos message for `tx`.
pub fn message(tx: &EthTx) -> pb::MsgEthereumTx {
    let to = tx
        .to
        .map_or_else(String::new, |a| Address::new(a).to_string());
    let accesses = tx
        .access_list
        .iter()
        .map(|(address, keys)| pb::AccessTuple {
            address: Address::new(*address).to_string(),
            storage_keys: keys
                .iter()
                .map(|k| B256::new(*k).to_string())
                .collect(),
        })
        .collect();
    let data = tx.data.clone().into();
    let (v, r, s) = (
        tx.v.clone().into(),
        tx.r.clone().into(),
        tx.s.clone().into(),
    );
    let (name, value) = match tx.kind {
        EthTxKind::Legacy => (
            "LegacyTx",
            pb::LegacyTx {
                nonce: tx.nonce,
                gas_price: tx.gas_fee_cap.to_string(),
                gas: tx.gas_limit,
                to,
                value: tx.value.to_string(),
                data,
                v,
                r,
                s,
            }
            .encode_to_vec(),
        ),
        EthTxKind::AccessList => (
            "AccessListTx",
            pb::AccessListTx {
                chain_id: tx.chain_id.to_string(),
                nonce: tx.nonce,
                gas_price: tx.gas_fee_cap.to_string(),
                gas: tx.gas_limit,
                to,
                value: tx.value.to_string(),
                data,
                accesses,
                v,
                r,
                s,
            }
            .encode_to_vec(),
        ),
        EthTxKind::DynamicFee => (
            "DynamicFeeTx",
            pb::DynamicFeeTx {
                chain_id: tx.chain_id.to_string(),
                nonce: tx.nonce,
                gas_tip_cap: tx.gas_tip_cap.to_string(),
                gas_fee_cap: tx.gas_fee_cap.to_string(),
                gas: tx.gas_limit,
                to,
                value: tx.value.to_string(),
                data,
                accesses,
                v,
                r,
                s,
            }
            .encode_to_vec(),
        ),
    };
    pb::MsgEthereumTx {
        data: Some(Any {
            type_url: format!("/eth.evm.v1.{name}"),
            value,
        }),
        hash: B256::new(tx.hash).to_string(),
        ..Default::default()
    }
}

/// The Cosmos transaction that carries `tx`. It has no signature of its own.
pub fn cosmos_tx(tx: &EthTx) -> Vec<u8> {
    let base = U256::from(BASE_FEE_WEI);
    let price = tx
        .gas_tip_cap
        .saturating_add(base)
        .min(tx.gas_fee_cap)
        .max(base);
    let fee = price.saturating_mul(U256::from(tx.gas_limit))
        / U256::from(WEI_PER_UNIBI);
    let amount = (!fee.is_zero()).then(|| Coin {
        denom: "unibi".into(),
        amount: fee.to_string(),
    });
    let body = TxBody {
        messages: vec![Any {
            type_url: MSG_ETHEREUM_TX.into(),
            value: message(tx).encode_to_vec(),
        }],
        extension_options: vec![Any {
            type_url: EXTENSION.into(),
            value: vec![],
        }],
        ..Default::default()
    };
    let auth = AuthInfo {
        fee: Some(Fee {
            amount: amount.into_iter().collect(),
            gas_limit: tx.gas_limit,
            ..Default::default()
        }),
        ..Default::default()
    };
    TxRaw {
        body_bytes: body.encode_to_vec().into(),
        auth_info_bytes: auth.encode_to_vec().into(),
        signatures: vec![],
    }
    .encode_to_vec()
}

/// The Ethereum transaction in message `index` of a Cosmos transaction.
pub fn eth_tx(decoded: &DecodedTx, index: usize) -> Option<EthTx> {
    // Old blocks hold transactions with several messages, which `eth_msg`
    // refuses, so give it one at a time.
    let one = DecodedTx {
        messages: vec![decoded.messages.get(index)?.clone()],
        ..decoded.clone()
    };
    one.eth_msg().ok()?.tx().ok()
}

/// The arguments of `eth_call` and its relatives.
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct CallArgs {
    pub from: Option<Address>,
    pub to: Option<Address>,
    #[serde(with = "optional_u64")]
    pub gas: Option<u64>,
    pub gas_price: Option<U256>,
    pub max_fee_per_gas: Option<U256>,
    pub max_priority_fee_per_gas: Option<U256>,
    pub value: Option<U256>,
    #[serde(with = "optional_u64")]
    pub nonce: Option<u64>,
    /// The older name of `input`.
    pub data: Option<Bytes>,
    pub input: Option<Bytes>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub access_list: Option<Vec<AccessTuple>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub chain_id: Option<U256>,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AccessTuple {
    pub address: Address,
    pub storage_keys: Vec<B256>,
}

mod optional_u64 {
    use alloy_primitives::U64;
    use serde::{Deserialize, Deserializer, Serialize, Serializer};

    pub fn serialize<S: Serializer>(
        n: &Option<u64>,
        s: S,
    ) -> Result<S::Ok, S::Error> {
        n.map(U64::from).serialize(s)
    }

    pub fn deserialize<'de, D: Deserializer<'de>>(
        d: D,
    ) -> Result<Option<u64>, D::Error> {
        Ok(Option::<U64>::deserialize(d)?.map(|n| n.to()))
    }
}

impl CallArgs {
    /// The transaction these arguments describe, without a signature.
    pub fn unsigned(&self) -> EthTx {
        let kind = if self.max_fee_per_gas.is_some() {
            EthTxKind::DynamicFee
        } else if self.access_list.is_some() {
            EthTxKind::AccessList
        } else {
            EthTxKind::Legacy
        };
        let price = self.gas_price.unwrap_or_default();
        let (fee_cap, tip_cap) = match self.max_fee_per_gas {
            Some(cap) => {
                (cap, self.max_priority_fee_per_gas.unwrap_or_default())
            }
            None => (price, price),
        };
        let chain_id = match kind {
            EthTxKind::Legacy => U256::ZERO,
            _ => self.chain_id.unwrap_or_default(),
        };
        let mut tx = EthTx {
            kind,
            chain_id,
            nonce: self.nonce.unwrap_or(0),
            gas_limit: self.gas.unwrap_or(0),
            gas_fee_cap: fee_cap,
            gas_tip_cap: tip_cap,
            to: self.to.map(|a| a.0 .0),
            value: self.value.unwrap_or_default(),
            data: self
                .input
                .as_ref()
                .or(self.data.as_ref())
                .map_or(vec![], |d| d.to_vec()),
            access_list: self
                .access_list
                .iter()
                .flatten()
                .map(|t| {
                    let keys = t.storage_keys.iter().map(|k| k.0).collect();
                    (t.address.0 .0, keys)
                })
                .collect(),
            v: vec![],
            r: vec![],
            s: vec![],
            hash: [0; 32],
        };
        tx.hash = keccak256(rlp::encode(&tx)).0;
        tx
    }
}

#[cfg(test)]
#[path = "tx_test.rs"]
mod tests;
