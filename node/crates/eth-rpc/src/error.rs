//! The error codes and texts that Ethereum clients expect.

use std::fmt::Display;

use serde_json::json;

pub use nibiru_node_rpc::jsonrpc::RpcError;

pub type Result<T> = std::result::Result<T, RpcError>;

/// A method that ran and failed.
pub fn failed(message: impl Display) -> RpcError {
    RpcError::new(-32000, &message.to_string(), "")
}

pub fn invalid_params(message: impl Display) -> RpcError {
    RpcError::new(-32602, &message.to_string(), "")
}

pub fn method_not_found(method: &str) -> RpcError {
    let message = format!("the method {method} does not exist/is not available");
    RpcError::new(-32601, &message, "")
}

/// The node has no room for another simulation. Clients may retry.
pub fn overloaded() -> RpcError {
    RpcError {
        data: json!({"reason": "rpc_overloaded"}),
        ..RpcError::new(-32005, "query capacity exhausted", "")
    }
}

/// Says what was being done when `e` happened.
pub fn within(e: RpcError, what: impl Display) -> RpcError {
    RpcError {
        message: format!("{what}: {}", e.message),
        ..e
    }
}
