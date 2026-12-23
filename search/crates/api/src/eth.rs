//! The Ethereum methods that the EVM index answers, over JSON-RPC only.

use std::sync::Arc;
use std::time::Instant;

use nibiru_search_evm::rpc::{call, hash_argument, transaction_json, RpcError, METHODS};
use nibiru_search_evm::{decode, eth_chain_id, Limits};
use nibiru_search_store::Engine;
use nibiru_search_types::{Error, Result, SearchStore};
use serde_json::value::RawValue;
use serde_json::Value;

use crate::methods::{Api, Failure};
use crate::server::{error, success, Held, Server};

/// Needs the transaction itself, which the search store has and the EVM index
/// does not.
const BY_HASH: &str = "eth_getTransactionByHash";

/// Answers one call under the limits every search has. `None` means that the
/// service does not have the method.
pub(crate) async fn reply<E: Engine + 'static>(
    server: Arc<Server<E>>,
    id: &Value,
    method: &str,
    params: Option<&RawValue>,
) -> Option<Held<String>> {
    let method = METHODS.into_iter().chain([BY_HASH]).find(|m| *m == method)?;
    // The request parsed, so its parameters do.
    let params = params.map_or(Value::Null, |p| serde_json::from_str(p.get()).unwrap_or_default());
    let owner = server.clone();
    let size = |result: &std::result::Result<String, RpcError>| {
        result.as_ref().map_or(0, String::len)
    };
    // Wallets poll for one transaction, and it costs a few reads, like `tx`.
    let search = matches!(method, "eth_getLogs" | "eth_getBlockReceipts");
    let result = server.limited(search, size, move |deadline, check| {
        let result = if method == BY_HASH {
            transaction(&owner.api, &params, deadline, check)
        } else {
            call(&owner.api.evm, Limits::default(), method, &params, check)
                .expect("the method is in the list")
        };
        Ok(result.map(|v| v.to_string()))
    });
    let failure = match result.await {
        Ok((Ok(result), share)) => return Some((success(id, &result), share)),
        Ok((Err(e), _)) => e,
        // The code Go's Ethereum server gives any failed call.
        Err(Failure::Call(message) | Failure::Params(message)) => RpcError { code: -32000, message },
    };
    Some((error(Some(id), (failure.code, &failure.message), ""), None))
}

/// A transaction in a block, else one in the node's mempool, else null. While
/// the index has gaps, a hash it does not know is an error, as for receipts.
fn transaction<E: Engine>(
    api: &Api<E>,
    params: &Value,
    deadline: Instant,
    check: &dyn Fn() -> Result<()>,
) -> std::result::Result<Value, RpcError> {
    let hash = hash_argument(params)?;
    check()?;
    let chain_id = |height| -> Result<u64> {
        let lost = || Error::Storage(format!("block {height} is missing"));
        Ok(eth_chain_id(&api.store.block_head(height)?.ok_or_else(lost)?.chain_id))
    };
    if let Some((receipt, _)) = api.evm.receipt(&hash)? {
        let (height, index) = (receipt.block_number, receipt.tx_index);
        let lost = || Error::Storage(format!("transaction {index} of block {height} is missing"));
        let record = api.store.tx(height, index)?.ok_or_else(lost)?;
        let tx = decode(&record.bytes)
            .and_then(|txs| txs.into_iter().nth(receipt.msg_index as usize))
            .ok_or_else(lost)?;
        return Ok(transaction_json(&tx, chain_id(height)?, Some(&receipt)));
    }
    let pending = api.node.pending(deadline)?;
    let found = pending.iter().filter_map(|tx| decode(tx)).flatten().find(|tx| tx.hash == hash);
    match (found, api.store.coverage()?.last()) {
        (Some(tx), Some((_, head))) => Ok(transaction_json(&tx, chain_id(*head)?, None)),
        _ => Ok(Value::Null),
    }
}
