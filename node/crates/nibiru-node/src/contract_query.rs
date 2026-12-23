//! The gRPC queries that a contract may send. It gets the response as JSON.

use nibiru_node_fees::{AuthModule, BankModule};
use nibiru_node_grpc::{to_json, POOL};
use nibiru_node_types::KvRead;
use nibiru_node_wasm_host as wasm;

/// Answers a query that Go accepts from contracts. `None` is any other path.
/// shortcut: Go accepts more paths, see `WasmAcceptedStargateQueries`. Add
/// them with recorded answers.
pub(crate) fn answer(
    store: &dyn KvRead,
    path: &str,
    data: &[u8],
) -> wasm::Result<Option<Vec<u8>>> {
    let answer = match path {
        "/cosmos.bank.v1beta1.Query/Balance"
        | "/cosmos.bank.v1beta1.Query/SupplyOf"
        | "/cosmos.bank.v1beta1.Query/AllBalances" => {
            BankModule::answer(store, path, data)
        }
        "/cosmos.auth.v1beta1.Query/Account" => {
            AuthModule::answer(store, path, data)
        }
        _ => return Ok(None),
    };
    let answer = answer.map_err(|error| match error.into() {
        // Go's gRPC errors have no code that a contract could see.
        wasm::Error::Abci { message, .. } => wasm::Error::undefined(message),
        error => error,
    })?;
    json(path, &answer).map(Some)
}

fn json(path: &str, answer: &[u8]) -> wasm::Result<Vec<u8>> {
    let (service, name) = path[1..].split_once('/').unwrap_or_default();
    let method = POOL
        .get_service_by_name(service)
        .and_then(|s| s.methods().find(|m| m.name() == name))
        .ok_or_else(|| {
            wasm::Error::Store(format!("{path} is not in the .proto files"))
        })?;
    to_json(&method.output(), answer)
        .map(String::into_bytes)
        .map_err(wasm::Error::undefined)
}
