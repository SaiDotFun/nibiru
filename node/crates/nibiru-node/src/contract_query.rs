//! The gRPC queries that a contract may send. It gets the response as JSON.

use nibiru_node_fees::{AuthModule, BankModule, GasKv};
use nibiru_node_grpc::{to_json, POOL};
use nibiru_node_types::{GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host as wasm;
use nibiru_std::proto::nibiru::sudo::QuerySudoersResponse;
use prost::Message;

use crate::sudo;

/// Answers a query that Go accepts from contracts. `None` is any other path.
/// `contract_query_modules` has the paths of the modules in contracts.
/// shortcut: Go also accepts the paths of `eth.evm.v1`. Add them with recorded
/// answers.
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

pub(crate) const SUDOERS: &str = "/nibiru.sudo.v1.Query/QuerySudoers";

/// The root and role members, for the gas of one read. Go looks for the
/// contract x-sudo without gas.
pub(crate) fn sudoers(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
) -> wasm::Result<Vec<u8>> {
    let key = sudo::sudoers_key(&*store)?;
    GasKv::new(store, gas).get(&key)?;
    let sudoers = sudo::sudoers(&*store)?;
    let sudoers = sudoers.ok_or_else(|| wasm::Error::undefined("no sudoers"))?;
    let answer = QuerySudoersResponse {
        sudoers: Some(sudoers),
    };
    json(SUDOERS, &answer.encode_to_vec())
}

pub(crate) fn json(path: &str, answer: &[u8]) -> wasm::Result<Vec<u8>> {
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

#[cfg(test)]
mod tests {
    use nibiru_node_fees::TxGas;
    use nibiru_node_types::MemStore;
    use nibiru_node_wasm_host::keys;

    use super::*;

    #[test]
    fn a_contract_pays_for_one_read_of_the_sudoers() {
        let contract = [7; 32];
        let record = br#"{"root":"nibi1a","roles":[]}"#;
        let mut store = MemStore::default();
        store.set(&keys::x_contract("x/sudo"), &contract).unwrap();
        let key = sudo::sudoers_key(&store).unwrap();
        assert!(key.ends_with(b"sudoers"));
        store.set(&key, record).unwrap();

        let mut paid = TxGas::unbounded(u64::MAX);
        GasKv::new(&mut store, &mut paid).get(&key).unwrap();
        let mut gas = TxGas::unbounded(u64::MAX);
        let answer = sudoers(&mut store, &mut gas).unwrap();
        assert_eq!(gas.used(), paid.used());
        let json = r#"{"sudoers":{"root":"nibi1a","roles":[]}}"#;
        assert_eq!(String::from_utf8(answer).unwrap(), json);
    }
}
