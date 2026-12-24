//! The queries of `evm/evmstate/grpc_query.go` that only read state.

use std::panic::{catch_unwind, AssertUnwindSafe};

use nibiru_node_evm::{layout, Sdb};
use nibiru_node_fees::{
    bech32_address, parse_bech32_address, sdk, Accounts, NativeBank,
};
use nibiru_node_store::store_key;
use nibiru_node_types::{self as types, KvRead};
use nibiru_node_wasm_host::WasmHost;
use nibiru_std::proto::eth::evm::{
    QueryCodeRequest, QueryCodeResponse, QueryEthAccountRequest,
    QueryEthAccountResponse, QueryStorageRequest, QueryStorageResponse,
    QueryValidatorAccountRequest, QueryValidatorAccountResponse,
};
use prost::Message;
use revm::primitives::{hex, Address, B256, KECCAK_EMPTY, U256};

use crate::evm::{params_key, validator_account};
use crate::queries::request;
use crate::{evm_call, QueryState, Result};

pub(crate) const QUERY: &str = "/eth.evm.v1.Query/";

/// Newer than the types of `nibiru-std`.
mod wire {
    #[derive(Clone, PartialEq, prost::Message)]
    pub struct BalanceRequest {
        #[prost(string, tag = "1")]
        pub address: String,
        #[prost(string, tag = "2")]
        pub token: String,
    }

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct FunTokenMappingRequest {
        #[prost(string, tag = "1")]
        pub token: String,
    }

    /// The mapping stays as it is stored.
    #[derive(Clone, PartialEq, prost::Message)]
    pub struct FunTokenMappingResponse {
        #[prost(bytes = "vec", optional, tag = "1")]
        pub fun_token: Option<Vec<u8>>,
    }

    /// The parameters stay encoded, so that no field is lost.
    #[derive(Clone, PartialEq, prost::Message)]
    pub struct ParamsResponse {
        #[prost(bytes = "vec", optional, tag = "1")]
        pub params: Option<Vec<u8>>,
    }
}

fn corrupt(what: &str) -> types::Error {
    types::Error::Store(format!("corrupt {what}"))
}

/// `common.HexToAddress` of text that passed `common.IsHexAddress`.
pub(crate) fn hex_address(text: &str) -> Option<Address> {
    let digits = text.strip_prefix("0x").or(text.strip_prefix("0X"));
    let bytes = hex::decode(digits.unwrap_or(text)).ok()?;
    Address::try_from(&bytes[..]).ok()
}

fn contract_address(text: &str) -> Result<Address> {
    Ok(hex_address(text).ok_or_else(|| {
        sdk::invalid_request(
            "rpc error: code = InvalidArgument desc = invalid zero address",
        )
    })?)
}

/// `common.HexToHash` and `common.HexToAddress`: the last `N` bytes of whatever
/// digits there are.
fn lenient_hex<const N: usize>(text: &str) -> [u8; N] {
    let digits = text.strip_prefix("0x").or(text.strip_prefix("0X"));
    let digits = digits.unwrap_or(text);
    let even = format!("{}{digits}", "0".repeat(digits.len() % 2));
    let bytes: Vec<u8> = even
        .as_bytes()
        .chunks(2)
        .map_while(|pair| hex::decode(pair).ok()?.pop())
        .collect();
    let mut out = [0; N];
    let bytes = &bytes[bytes.len().saturating_sub(N)..];
    out[N - bytes.len()..].copy_from_slice(bytes);
    out
}

/// The stored record of the first FunToken that an index has under `key`: 6 is
/// by ERC-20 address, 7 by denom.
fn funtoken(
    view: &dyn KvRead,
    index: u8,
    key: &[u8],
) -> Result<Option<Vec<u8>>> {
    let start = store_key("evm", &[&[index], key].concat());
    let first = view.range(Some(&start), None, false)?.next().transpose()?;
    let Some(id) = first.as_ref().and_then(|(k, _)| k.strip_prefix(&start[..]))
    else {
        return Ok(None);
    };
    let id = [&[5], id].concat();
    let record = view.get(&store_key("evm", &id))?;
    Ok(Some(record.ok_or_else(|| corrupt("FunToken index"))?))
}

/// The EVM address and the bank address behind a hex or bech32 address. A Wasm
/// contract has an EVM address only if it registered an alias.
fn resolve(
    state: &dyn KvRead,
    text: &str,
) -> Result<(Option<Address>, Vec<u8>)> {
    let registry = state.get(&store_key("evm", b"\x09wasm-20-registry\0"))?;
    let given = match hex_address(text) {
        Some(address) => address.to_vec(),
        None => parse_bech32_address(text).map_err(|e| {
            sdk::invalid_request(format!(
                "could not parse address as Nibiru Bech32 or Ethereum \
                 hexadecimal: {{ given: {text:?}, bech32 error: {e} }}"
            ))
        })?,
    };
    if let Ok(address) = Address::try_from(&given[..]) {
        let bank = layout::bank_address(state, registry.as_deref(), address)?;
        return Ok((Some(address), bank));
    }
    if given.len() != 32 {
        let length = given.len();
        return Err(sdk::invalid_request(format!(
            "invalid address length: {length}"
        ))
        .into());
    }
    let Some(registry) = registry else {
        return Ok((None, given));
    };
    let read = |map, address: &[u8]| {
        state.get(&layout::alias_key(&registry, map, address))
    };
    let Some(record) = read(1, &given)?.filter(|r| !r.is_empty()) else {
        return Ok((None, given));
    };
    // The alias, then the height of its registration.
    if record.len() != 28 || read(2, &record[..20])?.as_ref() != Some(&given) {
        return Err(corrupt("alias record").into());
    }
    Ok((Some(Address::from_slice(&record[..20])), given))
}

/// Answers a method of `eth.evm.v1.Query`. No request may stop the node, so a
/// panic is an answer as well.
pub(crate) fn answer(
    wasm: &WasmHost,
    state: &QueryState,
    path: &str,
    data: &[u8],
) -> Result<Vec<u8>> {
    catch_unwind(AssertUnwindSafe(|| run(wasm, state, path, data)))
        .unwrap_or_else(|_| Err(sdk::panicked("the query failed").into()))
}

fn run(
    wasm: &WasmHost,
    state: &QueryState,
    path: &str,
    data: &[u8],
) -> Result<Vec<u8>> {
    let view: &dyn KvRead = &*state.view;
    let balance = |address: &[u8]| -> Result<String> {
        use nibiru_node_fees::Bank;
        Ok(NativeBank.wei_balance(view, address)?.to_string())
    };
    let method = path.trim_start_matches(QUERY);
    Ok(match method {
        "Params" => {
            let params = Some(view.get(&params_key())?.unwrap_or_default());
            wire::ParamsResponse { params }.encode_to_vec()
        }
        "EthAccount" => {
            let request: QueryEthAccountRequest = request(path, data)?;
            let (address, bank) = resolve(view, &request.address)?;
            let account = match address {
                Some(address) => Accounts::get(view, &address[..])?,
                None => None,
            };
            let hash = account.as_ref().map_or(KECCAK_EMPTY, layout::code_hash);
            #[allow(deprecated)] // `balance` stays empty, as in Go.
            QueryEthAccountResponse {
                balance_wei: balance(&bank)?,
                code_hash: hash.to_string(),
                nonce: account.map_or(0, |a| a.base().sequence),
                eth_address: address.map_or_else(String::new, |a| a.to_string()),
                bech32_address: bech32_address(&bank),
                ..Default::default()
            }
            .encode_to_vec()
        }
        "Balance" => {
            let request: wire::BalanceRequest = request(path, data)?;
            if !request.token.is_empty() {
                return Err(sdk::not_supported(
                    "this node does not answer balances of tokens yet",
                )
                .into());
            }
            let (_, bank) = resolve(view, &request.address)?;
            #[allow(deprecated)]
            nibiru_std::proto::eth::evm::QueryBalanceResponse {
                balance_wei: balance(&bank)?,
                ..Default::default()
            }
            .encode_to_vec()
        }
        "Storage" => {
            let request: QueryStorageRequest = request(path, data)?;
            let address = contract_address(&request.address)?;
            let key = U256::from_be_bytes(lenient_hex::<32>(&request.key));
            let value = layout::load_slot(view, &address, key)?;
            let value = B256::from(value).to_string();
            QueryStorageResponse { value }.encode_to_vec()
        }
        "Code" => {
            let request: QueryCodeRequest = request(path, data)?;
            let address = contract_address(&request.address)?;
            let mut sdb = Sdb::open(view, &NativeBank, &|_| B256::ZERO)?;
            let hash = sdb.account(address)?;
            let hash = hash.as_ref().map_or(KECCAK_EMPTY, layout::code_hash);
            let code = sdb.code(hash)?.original_bytes().0;
            QueryCodeResponse { code }.encode_to_vec()
        }
        "FunTokenMapping" => {
            let request: wire::FunTokenMappingRequest = request(path, data)?;
            let token = &request.token;
            let denom = [token.as_bytes(), &[0]].concat();
            let fun_token = match funtoken(view, 7, &denom)? {
                None => funtoken(view, 6, &lenient_hex::<20>(token))?,
                found => found,
            };
            if fun_token.is_none() {
                return Err(sdk::key_not_found(format!(
                    "rpc error: code = NotFound desc = token mapping not \
                     found for {token}"
                ))
                .into());
            }
            wire::FunTokenMappingResponse { fun_token }.encode_to_vec()
        }
        "EthCall" => evm_call::call(wasm, state, data)?,
        "EstimateGas" => evm_call::estimate(wasm, state, data)?,
        "ValidatorAccount" => {
            let request: QueryValidatorAccountRequest = request(path, data)?;
            let text = &request.cons_address;
            let bad = |e: String| {
                sdk::invalid_request(format!(
                    "rpc error: code = InvalidArgument desc = {e}"
                ))
            };
            let (prefix, address) =
                bech32::decode(text).map_err(|e| bad(e.to_string()))?;
            if prefix.as_str() != "nibivalcons" {
                return Err(bad(format!(
                    "invalid Bech32 prefix; expected nibivalcons, got {prefix}"
                ))
                .into());
            }
            let account =
                validator_account(view, &address)?.ok_or_else(|| {
                    sdk::invalid_request(format!(
                        "validator not found for {text}"
                    ))
                })?;
            let stored = Accounts::get(view, &account)?;
            let base = stored.as_ref().map(|a| a.base());
            QueryValidatorAccountResponse {
                account_address: bech32_address(&account),
                sequence: base.map_or(0, |a| a.sequence),
                account_number: base.map_or(0, |a| a.account_number),
            }
            .encode_to_vec()
        }
        _ => {
            return Err(sdk::unknown_request(format!(
                "unknown evm query: {method}"
            ))
            .into())
        }
    })
}
