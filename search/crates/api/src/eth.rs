//! The Ethereum methods that the EVM index answers, over JSON-RPC only.

use std::sync::Arc;

use nibiru_search_evm::rpc::{call, RpcError, METHODS};
use nibiru_search_evm::Limits;
use nibiru_search_store::Engine;
use serde_json::value::RawValue;
use serde_json::Value;

use crate::methods::Failure;
use crate::server::{error, success, Held, Server};

/// Answers one call under the limits every search has. `None` means that the
/// EVM index does not have the method.
pub(crate) async fn reply<E: Engine + 'static>(
    server: Arc<Server<E>>,
    id: &Value,
    method: &str,
    params: Option<&RawValue>,
) -> Option<Held<String>> {
    let method = METHODS.into_iter().find(|m| *m == method)?;
    // The request parsed, so its parameters do.
    let params = params.map_or(Value::Null, |p| serde_json::from_str(p.get()).unwrap_or_default());
    let evm = server.api.evm.clone();
    let size = |result: &std::result::Result<String, RpcError>| {
        result.as_ref().map_or(0, String::len)
    };
    // Wallets poll for a receipt, and one costs a few reads, like `tx`.
    let search = matches!(method, "eth_getLogs" | "eth_getBlockReceipts");
    let result = server.limited(search, size, move |_, check| {
        let result = call(&evm, Limits::default(), method, &params, check);
        Ok(result.expect("the method is in the list").map(|v| v.to_string()))
    });
    let failure = match result.await {
        Ok((Ok(result), share)) => return Some((success(id, &result), share)),
        Ok((Err(e), _)) => e,
        // The code Go's Ethereum server gives any failed call.
        Err(Failure::Call(message) | Failure::Params(message)) => RpcError { code: -32000, message },
    };
    Some((error(Some(id), (failure.code, &failure.message), ""), None))
}
