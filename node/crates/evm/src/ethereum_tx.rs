//! The `MsgEthereumTx` message and the evm module's end block, around
//! [`crate::transact`]: `EthereumTx` in `evm/evmstate/msg_server.go` and
//! `evm/evmstate/hooks.go`.
//!
//! The ante handler has checked the signature, nonce and balance and has taken
//! the full gas cost. This returns what was not used.

use crate::exec::{BlockConfig, Evm, Message, MessageError};
use crate::layout::{self, EVM};
use crate::text;
use base64::Engine;
use nibiru_node_fees::{self as fees, refund_gas, take_wei_block_delta};
use nibiru_node_store::store_key;
use nibiru_node_types::{Batch, Event, KvRead, KvWrite};
use nibiru_std::proto::eth::evm as proto;
use prost::Message as _;
use revm::primitives::alloy_primitives::{Bloom, BloomInput};
use revm::primitives::{hex, Address, B256, U256};

/// What a block's Ethereum transactions share. Starts empty in every block.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct BlockProgress {
    pub tx_index: u64,
    pub log_count: u64,
    pub bloom: Bloom,
    /// See [`crate::transact`].
    pub last_error: Option<String>,
}

pub struct EthereumTx {
    pub msg: Message,
    pub hash: B256,
    /// The type byte: 0 legacy, 1 access list, 2 dynamic fee.
    pub tx_type: u8,
    /// What the ante handler charged per gas, or `None` if it charged nothing.
    pub paid_per_gas: Option<U256>,
    /// SHA-256 of the Cosmos transaction.
    pub cosmos_hash: [u8; 32],
    pub block_hash: B256,
    /// How many events the ante handler had emitted. A failed transaction
    /// keeps at most this many of its own.
    pub ante_events: usize,
}

#[derive(Debug)]
pub struct EthereumTxOutcome {
    pub gas_used: u64,
    /// [`crate::text_bytes`] gives the bytes a Go node has.
    pub vm_error: String,
    /// Encoded `MsgEthereumTxResponse`.
    pub response: Vec<u8>,
    pub events: Vec<Event>,
    pub writes: Batch,
}

/// `Message(MessageError::Node)` is a failure of the node. Every other error
/// is the transaction's own.
#[derive(Debug, thiserror::Error)]
pub enum EthereumTxError {
    #[error("EthereumTx error: Wasm aliases cannot sign Ethereum transactions")]
    AliasSender,
    #[error("EthereumTx error: consensus error in ethereum message: {0}")]
    Message(#[from] MessageError),
    #[error(
        "EthereumTx error: error refunding leftover gas to sender {0}: {1}"
    )]
    Refund(Address, fees::Error),
}

impl From<nibiru_node_types::Error> for EthereumTxError {
    fn from(e: nibiru_node_types::Error) -> Self {
        Self::Message(e.into())
    }
}

/// Runs a transaction on top of `state` without changing it. On success the
/// caller applies `writes`, and `progress` has moved past the transaction. On
/// an error only `progress.last_error` may have changed, as it is not state.
pub fn execute_ethereum_tx(
    state: &dyn KvRead,
    block: &BlockConfig<'_>,
    progress: &mut BlockProgress,
    tx: &EthereumTx,
) -> Result<EthereumTxOutcome, EthereumTxError> {
    let mut msg = tx.msg.clone();
    if tx.paid_per_gas.is_none() {
        msg.gas_price = 0;
    }
    let mut evm = Evm::new(state, block, &msg)?;
    if evm.state().bank_address(msg.from)?.len() == 32 {
        return Err(EthereumTxError::AliasSender);
    }
    evm.last_error = progress.last_error.take();
    let result = evm.finish(&msg);
    progress.last_error = evm.last_error.take();
    let (receipt, logs, mut events) = result?;
    let mut store = evm.into_store();
    let failed = !receipt.vm_error.is_empty();

    let mut bloom = progress.bloom;
    let logs: Vec<proto::Log> = logs
        .iter()
        .enumerate()
        .map(|(i, log)| {
            bloom.accrue(BloomInput::Raw(&log.address[..]));
            for topic in log.data.topics() {
                bloom.accrue(BloomInput::Raw(&topic[..]));
            }
            proto::Log {
                address: log.address.to_string(),
                topics: log
                    .data
                    .topics()
                    .iter()
                    .map(hex::encode_prefixed)
                    .collect(),
                data: log.data.data.0.clone(),
                block_number: block.ctx.height,
                tx_hash: hex::encode_prefixed(tx.hash),
                tx_index: progress.tx_index,
                block_hash: hex::encode_prefixed(tx.block_hash),
                index: progress.log_count + i as u64,
                removed: false,
            }
        })
        .collect();

    if let Some(price) = tx.paid_per_gas {
        let left = msg.gas_limit.saturating_sub(receipt.gas_used);
        let refund =
            refund_gas(block.bank, &mut store, &msg.from[..], left, price);
        events.extend(refund.map_err(|e| match e {
            fees::Error::Node(e) => e.into(),
            e => EthereumTxError::Refund(msg.from, e),
        })?);
    }
    if failed {
        events.truncate(tx.ante_events);
    }
    let hash = hex::encode_prefixed(tx.hash);
    events.extend(tx_events(tx, &msg, &hash, progress.tx_index, &receipt));
    events.push(typed("EventTxLog", vec![("logs", json_logs(&logs))]));

    *progress = BlockProgress {
        tx_index: progress.tx_index + 1,
        log_count: progress.log_count + logs.len() as u64,
        bloom,
        last_error: progress.last_error.take(),
    };
    let gas_used = receipt.gas_used;
    let mut vm_error = receipt.vm_error;
    if let (true, Some(last)) = (failed, &progress.last_error) {
        // The response has it, the events do not.
        vm_error = format!("{vm_error}: {last}");
    }
    let response = encode_response(proto::MsgEthereumTxResponse {
        hash,
        logs,
        ret: receipt.output.0.clone(),
        vm_error: vm_error.clone(),
        gas_used,
    });
    Ok(EthereumTxOutcome {
        gas_used,
        vm_error,
        response,
        events,
        writes: store.into_batch(),
    })
}

/// Writes `vm_error` with the bytes it has in Go, which need not be UTF-8.
fn encode_response(mut response: proto::MsgEthereumTxResponse) -> Vec<u8> {
    let vm_error = text::to_bytes(&std::mem::take(&mut response.vm_error));
    let gas_used = std::mem::take(&mut response.gas_used);
    let mut out = response.encode_to_vec();
    if !vm_error.is_empty() {
        prost::encoding::bytes::encode(4, &vm_error, &mut out);
    }
    if gas_used != 0 {
        prost::encoding::uint64::encode(5, &gas_used, &mut out);
    }
    out
}

fn tx_events(
    tx: &EthereumTx,
    msg: &Message,
    hash: &str,
    index: u64,
    receipt: &crate::Receipt,
) -> Vec<Event> {
    let from = msg.from.to_string();
    let to = msg.to.map(|a| a.to_string()).unwrap_or_default();
    let mut events = vec![
        typed(
            "EventEthereumTx",
            vec![
                ("amount", json_string("")),
                ("eth_hash", json_string(hash)),
                ("gas_used", json_string(&receipt.gas_used.to_string())),
                ("hash", json_string(&hex::encode_upper(tx.cosmos_hash))),
                ("index", json_string(&index.to_string())),
                ("recipient", json_string(&to)),
                ("vm_error", json_string(&receipt.vm_error)),
            ],
        ),
        Event {
            kind: "message".into(),
            attributes: vec![
                ("module".into(), "evm".into()),
                ("sender".into(), from.clone()),
                ("tx_type".into(), tx.tx_type.to_string()),
            ],
        },
    ];
    if !receipt.vm_error.is_empty() {
        return events;
    }
    let contract = |name, address: &str| {
        typed(
            name,
            vec![
                ("contract_addr", json_string(address)),
                ("sender", json_string(&from)),
            ],
        )
    };
    if msg.to.is_none() {
        let address = msg.from.create(msg.nonce).to_string();
        events.push(contract("EventContractDeployed", &address));
    } else if !msg.data.is_empty() {
        events.push(contract("EventContractExecuted", &to));
    } else if !msg.value.is_zero() {
        events.push(typed(
            "EventTransfer",
            vec![
                ("amount", json_string(&msg.value.to_string())),
                ("recipient", json_string(&to)),
                ("sender", json_string(&from)),
            ],
        ));
    }
    events
}

/// Publishes the block's bloom filter, and records any wei that the block's
/// transactions created or destroyed.
pub fn end_block(
    store: &mut dyn KvWrite,
    bloom: &Bloom,
) -> fees::Result<Vec<Event>> {
    let mut events = vec![typed(
        "EventBlockBloom",
        vec![("bloom", json_string(&hex::encode(bloom)))],
    )];
    let (negative, delta) = take_wei_block_delta(store)?;
    if !delta.is_zero() {
        let key = store_key(EVM, &[&[8][..], &0u64.to_be_bytes()].concat());
        let old = store.get(&key)?.unwrap_or_default();
        let old = std::str::from_utf8(&old)
            .map_err(|_| layout::corrupt("wei delta"))?;
        let (old_negative, old) = match old.strip_prefix('-') {
            Some(o) => (true, o),
            None => (false, old),
        };
        let old = if old.is_empty() {
            Ok(U256::ZERO)
        } else {
            U256::from_str_radix(old, 10)
        };
        let old = old.map_err(|_| layout::corrupt("wei delta"))?;
        let (net_negative, net) = if old_negative == negative {
            let net = old
                .checked_add(delta)
                .ok_or_else(|| layout::corrupt("wei delta"))?;
            (negative, net)
        } else if old >= delta {
            (old_negative, old - delta)
        } else {
            (negative, delta - old)
        };
        let show = |negative: bool, n: U256| {
            if negative && !n.is_zero() {
                format!("-{n}")
            } else {
                n.to_string()
            }
        };
        let (net, delta) = (show(net_negative, net), show(negative, delta));
        store.set(&key, net.as_bytes())?;
        events.push(typed(
            "EventWeiBlockDelta",
            vec![
                ("block_number", json_string("0")),
                ("net_wei_block_delta", json_string(&net)),
                ("wei_block_delta", json_string(&delta)),
            ],
        ));
    }
    Ok(events)
}

/// A typed event: one JSON value per field, sorted by field name.
fn typed(name: &str, fields: Vec<(&str, String)>) -> Event {
    Event {
        kind: format!("eth.evm.v1.{name}"),
        attributes: fields
            .into_iter()
            .map(|(k, v)| (k.to_string(), v))
            .collect(),
    }
}

/// `json.Marshal` of a string, which also escapes HTML.
pub(crate) fn json_string(s: &str) -> String {
    let mut out = String::with_capacity(s.len() + 2);
    out.push('"');
    for chunk in text::to_bytes(s).utf8_chunks() {
        for c in chunk.valid().chars() {
            json_char(c, &mut out);
        }
        out.extend(chunk.invalid().iter().map(|_| "\\ufffd"));
    }
    out.push('"');
    out
}

fn json_char(c: char, out: &mut String) {
    match c {
        '"' => out.push_str("\\\""),
        '\\' => out.push_str("\\\\"),
        '\n' => out.push_str("\\n"),
        '\r' => out.push_str("\\r"),
        '\t' => out.push_str("\\t"),
        '\u{8}' => out.push_str("\\b"),
        '\u{c}' => out.push_str("\\f"),
        '<' | '>' | '&' | '\u{2028}' | '\u{2029}' | '\0'..='\u{1f}' => {
            out.push_str(&format!("\\u{:04x}", c as u32))
        }
        c => out.push(c),
    }
}

fn json_logs(logs: &[proto::Log]) -> String {
    let log = |l: &proto::Log| {
        let topics: Vec<String> =
            l.topics.iter().map(|t| json_string(t)).collect();
        let data = if l.data.is_empty() {
            "null".to_string()
        } else {
            json_string(
                &base64::engine::general_purpose::STANDARD.encode(&l.data),
            )
        };
        format!(
            "{{\"address\":{},\"topics\":[{}],\"data\":{data},\"block_number\":\"{}\",\"tx_hash\":{},\"tx_index\":\"{}\",\"block_hash\":{},\"index\":\"{}\",\"removed\":false}}",
            json_string(&l.address),
            topics.join(","),
            l.block_number,
            json_string(&l.tx_hash),
            l.tx_index,
            json_string(&l.block_hash),
            l.index
        )
    };
    format!("[{}]", logs.iter().map(log).collect::<Vec<_>>().join(","))
}
