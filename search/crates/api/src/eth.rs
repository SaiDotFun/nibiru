//! The Ethereum methods that the EVM index answers, over JSON-RPC only.

use std::sync::Arc;
use std::time::Instant;

use nibiru_search_evm::rpc::{
    hash_argument, transaction_json, write, RpcError, METHODS,
};
use nibiru_search_evm::{decode, eth_chain_id, Hash, Limits};
use nibiru_search_store::Engine;
use nibiru_search_types::{Error, Result, SearchStore};
use serde_json::value::RawValue;
use serde_json::Value;

use crate::methods::{Api, Failure};
use crate::server::{begin_success, error, success, Held, Server, TIME_LIMIT};
use crate::slow::eth_shape;

/// Needs the transaction itself, which the search store has and the EVM index
/// does not.
const BY_HASH: &str = "eth_getTransactionByHash";

/// What a method gives: its result as JSON, or why there is none.
type Outcome = std::result::Result<String, RpcError>;

pub(crate) fn names() -> impl Iterator<Item = &'static str> {
    METHODS.into_iter().chain([BY_HASH])
}

/// Answers one call under the limits every search has. `None` means that the
/// service does not have the method.
pub(crate) async fn reply<E: Engine + 'static>(
    server: Arc<Server<E>>,
    id: &Value,
    method: &str,
    params: Option<&RawValue>,
) -> Option<Held<String>> {
    let method = names().find(|m| *m == method)?;
    // The request parsed, so its parameters do.
    let params = params.map_or(Value::Null, |p| {
        serde_json::from_str(p.get()).unwrap_or_default()
    });
    let counting = server.clone();
    let result = if method == BY_HASH {
        match hash_argument(&params) {
            Ok(hash) => {
                transaction(server, hash).await.map(|(outcome, share)| {
                    (outcome.map(|result| success(id, &result)), share)
                })
            }
            Err(e) => Ok((Err(e), None)),
        }
    } else {
        // Wallets poll for a receipt, and one costs a few reads, like `tx`.
        let search = matches!(method, "eth_getLogs" | "eth_getBlockReceipts");
        let owner = server.clone();
        // The result goes straight into the reply, so that it is held once.
        let mut reply = begin_success(id);
        let work = move |deadline: Instant, check: &dyn Fn() -> Result<()>| {
            let evm = &owner.api.evm;
            let result = write(
                evm,
                Limits::default(),
                method,
                &params,
                check,
                &mut reply,
            )
            .expect("the method is in the list");
            if out_of_time(&result, deadline) {
                owner.slow.write(method, || eth_shape(&params));
            }
            Ok(result.map(|()| {
                reply.push('}');
                // Its length counts against the memory for replies.
                reply.shrink_to_fit();
                reply
            }))
        };
        server.limited(search, size, work).await
    };
    let failure = match result {
        Ok((Ok(reply), share)) => {
            counting.calls.count(method, None);
            return Some((reply, share));
        }
        Ok((Err(e), _)) => e,
        // The code Go's Ethereum server gives any failed call.
        Err(Failure::Call(message) | Failure::Params(message)) => RpcError {
            code: -32000,
            message,
        },
    };
    counting.calls.count(method, Some(&failure.message));
    Some((error(Some(id), (failure.code, &failure.message), ""), None))
}

/// A client that left ends its call with the same error, but earlier.
fn out_of_time<T>(
    result: &std::result::Result<T, RpcError>,
    deadline: Instant,
) -> bool {
    result.as_ref().is_err_and(|e| e.message == TIME_LIMIT)
        && Instant::now() >= deadline
}

fn size(outcome: &Outcome) -> usize {
    outcome.as_ref().map_or(0, String::len)
}

/// A transaction in a block, else one in the node's mempool, else null. While
/// the index has gaps, a hash that is in neither is an error, as for receipts.
///
/// Wallets poll for a transaction, so the index is read without a search place.
/// The request to the node takes one, like the proof of `tx`.
async fn transaction<E: Engine + 'static>(
    server: Arc<Server<E>>,
    hash: Hash,
) -> std::result::Result<Held<Outcome>, Failure> {
    let owner = server.clone();
    let known_size = |known: &Option<Outcome>| known.as_ref().map_or(0, size);
    let (known, share) = server
        .limited(false, known_size, move |_, check| {
            check()?;
            match included(&owner.api, &hash) {
                // The mempool can have a transaction that no block has yet.
                Ok(None) | Err(Error::NotCovered { .. }) => Ok(None),
                Ok(Some(found)) => Ok(Some(Ok(found))),
                Err(e) => Ok(Some(Err(RpcError::from(e)))),
            }
        })
        .await?;
    if let Some(outcome) = known {
        return Ok((outcome, share));
    }
    let owner = server.clone();
    let work = move |deadline: Instant, check: &dyn Fn() -> Result<()>| {
        let api = &owner.api;
        let look = || -> Result<String> {
            let waiting = api.node.pending(deadline, check)?;
            let mut waiting =
                waiting.iter().filter_map(|tx| decode(tx)).flatten();
            if let Some(tx) = waiting.find(|tx| tx.hash == hash) {
                let chain_id = eth_chain_id(api.evm.chain_id());
                return Ok(transaction_json(&tx, chain_id, None).to_string());
            }
            // It can have moved from the mempool to a block since the first look.
            Ok(included(api, &hash)?.unwrap_or_else(|| "null".into()))
        };
        let result = look().map_err(RpcError::from);
        if out_of_time(&result, deadline) {
            owner.slow.write(BY_HASH, Vec::new);
        }
        Ok(result)
    };
    server.limited(true, size, work).await
}

/// The transaction of an indexed block as JSON.
fn included<E: Engine>(api: &Api<E>, hash: &Hash) -> Result<Option<String>> {
    let Some((receipt, _)) = api.evm.receipt(hash)? else {
        return Ok(None);
    };
    let (height, index) = (receipt.block_number, receipt.tx_index);
    let lost = || {
        Error::Storage(format!(
            "transaction {index} of block {height} is missing"
        ))
    };
    let record = api.store.tx(height, index)?.ok_or_else(lost)?;
    let tx = decode(&record.bytes)
        .and_then(|txs| txs.into_iter().nth(receipt.msg_index as usize))
        .ok_or_else(lost)?;
    let chain_id = eth_chain_id(api.evm.chain_id());
    Ok(Some(
        transaction_json(&tx, chain_id, Some(&receipt)).to_string(),
    ))
}
