//! Queries that read records and never run a contract. Most are about modules
//! that live in contracts, whose records Go's adapters read in the same way.

use bech32::{primitives::decode::CheckedHrpstring, Bech32};
use nibiru_node_fees::{sdk, validate_denom};
use nibiru_node_store::store_key;
use nibiru_node_types::{KvRead, Record};
use nibiru_node_wasm_host::keys;
use nibiru_std::proto::cosmos::bank::v1beta1::{
    QueryBalanceRequest, QueryDenomsMetadataResponse,
};
use nibiru_std::proto::cosmos::base::query::v1beta1::PageResponse;
use nibiru_std::proto::nibiru::{inflation, sudo};
use prost::Message;
use serde::{de::DeserializeOwned, Deserialize, Deserializer};

use crate::queries_gov::proposals;
use crate::queries_staking as staking;
use crate::queries_wasm as wasm;
use crate::{Error, Result};

/// Answers `path`, or returns `None` if it is not one of these queries.
pub(crate) fn answer(
    view: &dyn KvRead,
    path: &str,
    data: &[u8],
) -> Result<Option<Vec<u8>>> {
    if path.starts_with(staking::QUERY) {
        return staking::answer(view, path, data);
    }
    Ok(Some(match path {
        "/cosmos.bank.v1beta1.Query/DenomsMetadata" => {
            metadata(view, path, data)?
        }
        "/cosmos.gov.v1.Query/Proposals" => proposals(view, path, data)?,
        "/nibiru.sudo.v1.Query/QueryZeroGasActors" => zero_gas_actors(view)?,
        "/nibiru.inflation.v1.Query/Params" => inflation_params(view)?,
        "/nibiru.inflation.v1.Query/Period" => inflation_period(view)?,
        "/cosmwasm.wasm.v1.Query/AllContractState" => {
            wasm::all_contract_state(view, path, data)?
        }
        "/cosmwasm.wasm.v1.Query/Codes" => wasm::codes(view, path, data)?,
        _ => return Ok(None),
    }))
}

/// Go tells an empty key from an absent one.
#[derive(Clone, PartialEq, prost::Message)]
pub(crate) struct PageRequest {
    #[prost(bytes = "vec", optional, tag = "1")]
    pub key: Option<Vec<u8>>,
    #[prost(uint64, tag = "2")]
    pub offset: u64,
    #[prost(uint64, tag = "3")]
    pub limit: u64,
    #[prost(bool, tag = "4")]
    pub count_total: bool,
    #[prost(bool, tag = "5")]
    pub reverse: bool,
}

/// Every request with nothing but a page.
#[derive(Clone, PartialEq, prost::Message)]
pub(crate) struct ListRequest {
    #[prost(message, optional, tag = "1")]
    pub pagination: Option<PageRequest>,
}

/// `query.FilteredPaginate`: a page of the records under `prefix` that `read`
/// accepts. It gets keys without the prefix. With a `read` that accepts every
/// record, this is also `query.Paginate`.
pub(crate) fn paginate<T>(
    view: &dyn KvRead,
    prefix: &[u8],
    page: Option<PageRequest>,
    mut read: impl FnMut(&[u8], &[u8]) -> Result<Option<T>>,
) -> Result<(Vec<T>, Option<PageResponse>)> {
    let page = page.unwrap_or_default();
    if page.offset > 0 && page.key.is_some() {
        return Err(status(
            "Internal",
            "invalid request, either offset or key is expected, got both",
        ));
    }
    let limit = if page.limit == 0 { 100 } else { page.limit };
    let count_total = page.count_total || page.limit == 0;
    let key = page.key.unwrap_or_default();
    let (start, end) = range(view, prefix, &key, page.reverse)?;
    // Go's sums wrap around.
    let last = page.offset.wrapping_add(limit);
    let (mut hits, mut found, mut next_key) = (0u64, vec![], None);
    for record in view.range(Some(&start), Some(&end), page.reverse)? {
        let (record_key, value) = record?;
        let record_key = &record_key[prefix.len()..];
        if !key.is_empty() && hits == limit {
            next_key = Some(record_key.to_vec());
            break;
        }
        if let Some(item) = read(record_key, &value)? {
            if !key.is_empty() || (hits >= page.offset && hits < last) {
                found.push(item);
            }
            hits += 1;
        }
        if key.is_empty() && hits == last.wrapping_add(1) {
            next_key.get_or_insert_with(|| record_key.to_vec());
            if !count_total {
                break;
            }
        }
    }
    let response = PageResponse {
        next_key: next_key.unwrap_or_default().into(),
        // A page by key has no total.
        total: if count_total && key.is_empty() {
            hits
        } else {
            0
        },
    };
    Ok((found, Some(response)))
}

/// The bounds of a page that starts at `key`.
fn range(
    view: &dyn KvRead,
    prefix: &[u8],
    key: &[u8],
    reverse: bool,
) -> Result<Record> {
    let from = [prefix, key].concat();
    let mut end = prefix.to_vec();
    // The store's name is part of `prefix`, so a byte below 0xFF is left.
    while end.pop_if(|last| *last == 0xFF).is_some() {}
    if let Some(last) = end.last_mut() {
        *last += 1;
    }
    if !reverse || key.is_empty() {
        return Ok((from, end));
    }
    // Go ends a reverse page before the record that follows the first one at or
    // after the key. It reads everything if there is no first one, and panics
    // if none follows.
    let mut records = view.range(Some(&from), Some(&end), false)?;
    if records.next().transpose()?.is_some() {
        end = match records.next().transpose()? {
            Some((next, _)) => next,
            None => {
                return Err(sdk::panicked(
                    "prefixIterator invalid, cannot call Key()",
                )
                .into())
            }
        };
    }
    drop(records);
    Ok((prefix.to_vec(), end))
}

/// A gRPC status as Go's ABCI query reports it.
pub(crate) fn status(code: &str, message: impl std::fmt::Display) -> Error {
    let log = format!("rpc error: code = {code} desc = {message}");
    match code {
        "InvalidArgument" => sdk::invalid_request(log),
        "NotFound" => sdk::key_not_found(log),
        _ => sdk::unknown_request(log),
    }
    .into()
}

/// Refuses what Go's handlers refuse before they read the state, with the
/// status that tells a client its request is wrong.
pub(crate) fn check_account_request(path: &str, data: &[u8]) -> Result<()> {
    #[derive(Clone, PartialEq, prost::Message)]
    struct AccountRequest {
        #[prost(string, tag = "1")]
        address: String,
    }
    // The first field of the other requests is no address.
    if !matches!(
        path,
        "/cosmos.auth.v1beta1.Query/Account"
            | "/cosmos.bank.v1beta1.Query/Balance"
            | "/cosmos.bank.v1beta1.Query/AllBalances"
    ) {
        return Ok(());
    }
    let invalid = |text: String| status("InvalidArgument", text);
    if path == "/cosmos.bank.v1beta1.Query/Balance" {
        let QueryBalanceRequest { denom, .. } = request(path, data)?;
        validate_denom(&denom).map_err(invalid)?;
    }
    let text = request::<AccountRequest>(path, data)?.address;
    let checked = address(&text, "nibi");
    match path {
        "/cosmos.auth.v1beta1.Query/Account" if text.is_empty() => {
            Err(invalid("Address cannot be empty".into()))
        }
        "/cosmos.auth.v1beta1.Query/Account" => checked
            .map_err(|e| sdk::invalid_request(e).into())
            .map(drop),
        _ => checked
            .map_err(|e| invalid(format!("invalid address: {e}")))
            .map(drop),
    }
}

/// Go's ABCI query keeps the codes of `sdk` errors and of a recovered panic
/// ("undefined"). A module's own error becomes an unknown request.
pub(crate) fn as_go_reports(error: Error) -> Error {
    match error {
        Error::Abci { codespace, log, .. }
            if codespace != "sdk" && codespace != "undefined" =>
        {
            sdk::unknown_request(log).into()
        }
        error => error,
    }
}

/// The prefix of the records of the contract that has `role`.
pub(crate) fn contract_store(
    view: &dyn KvRead,
    role: &str,
) -> Result<Option<Vec<u8>>> {
    let contract = view.get(&keys::x_contract(role))?;
    Ok(contract.map(|address| keys::contract_store(&address)))
}

pub(crate) fn from_json<T: DeserializeOwned>(json: &[u8]) -> Result<T> {
    serde_json::from_slice(json)
        .map_err(|e| Error::Node(format!("corrupt contract record: {e}")))
}

pub(crate) fn from_proto<T: Message + Default>(data: &[u8]) -> Result<T> {
    T::decode(data).map_err(|e| Error::Node(format!("corrupt record: {e}")))
}

/// Contracts write 64-bit integers as JSON strings.
pub(crate) fn from_text<'de, D, T>(d: D) -> std::result::Result<T, D::Error>
where
    D: Deserializer<'de>,
    T: std::str::FromStr<Err: std::fmt::Display>,
{
    let text = String::deserialize(d)?;
    text.parse().map_err(serde::de::Error::custom)
}

fn metadata(view: &dyn KvRead, path: &str, data: &[u8]) -> Result<Vec<u8>> {
    let ListRequest { pagination } = request(path, data)?;
    let prefix = store_key("bank", &[1]);
    let (metadatas, pagination) =
        paginate(view, &prefix, pagination, |_, value| {
            from_proto(value).map(Some)
        })?;
    Ok(QueryDenomsMetadataResponse {
        metadatas,
        pagination,
    }
    .encode_to_vec())
}

fn zero_gas_actors(view: &dyn KvRead) -> Result<Vec<u8>> {
    let actors = Some(crate::evm::zero_gas_actors(view)?);
    Ok(sudo::QueryZeroGasActorsResponse { actors }.encode_to_vec())
}

/// A `collections.Item` of a Go module.
fn native_item(
    view: &dyn KvRead,
    store: &str,
    namespace: u8,
) -> Result<Option<Vec<u8>>> {
    let key = [&[namespace][..], &[0; 8]].concat();
    Ok(view.get(&store_key(store, &key))?)
}

/// The x-mint contract's `state`.
#[derive(Deserialize)]
struct Mint {
    params: MintParams,
    #[serde(deserialize_with = "from_text")]
    period: u64,
}

#[derive(Deserialize)]
struct MintParams {
    inflation_enabled: bool,
    polynomial_factors: Vec<String>,
    inflation_distribution: MintDistribution,
    #[serde(deserialize_with = "from_text")]
    epochs_per_period: u64,
    #[serde(deserialize_with = "from_text")]
    periods_per_year: u64,
    #[serde(deserialize_with = "from_text")]
    max_period: u64,
    has_inflation_started: bool,
}

#[derive(Deserialize)]
struct MintDistribution {
    staking_rewards: String,
    community_pool: String,
    strategic_reserves: String,
}

fn mint_contract(view: &dyn KvRead) -> Result<Option<Mint>> {
    let Some(store) = contract_store(view, "x/mint")? else {
        return Ok(None);
    };
    let state = view.get(&[&store[..], b"state"].concat())?;
    from_json(&state.unwrap_or_default()).map(Some)
}

fn inflation_params(view: &dyn KvRead) -> Result<Vec<u8>> {
    let params = match mint_contract(view)? {
        Some(Mint { params: p, .. }) => {
            let shares = p.inflation_distribution;
            inflation::Params {
                inflation_enabled: p.inflation_enabled,
                polynomial_factors: p
                    .polynomial_factors
                    .iter()
                    .map(|f| proto_decimal(f))
                    .collect::<Result<_>>()?,
                inflation_distribution: Some(inflation::InflationDistribution {
                    staking_rewards: proto_decimal(&shares.staking_rewards)?,
                    community_pool: proto_decimal(&shares.community_pool)?,
                    strategic_reserves: proto_decimal(
                        &shares.strategic_reserves,
                    )?,
                }),
                epochs_per_period: p.epochs_per_period,
                periods_per_year: p.periods_per_year,
                max_period: p.max_period,
                has_inflation_started: p.has_inflation_started,
            }
        }
        None => {
            from_proto(&native_item(view, "inflation", 2)?.unwrap_or_default())?
        }
    };
    let params = Some(params);
    Ok(inflation::QueryParamsResponse { params }.encode_to_vec())
}

fn inflation_period(view: &dyn KvRead) -> Result<Vec<u8>> {
    let period = match mint_contract(view)? {
        Some(mint) => mint.period,
        None => match native_item(view, "inflation", 0)? {
            Some(record) => u64::from_be_bytes(
                record
                    .try_into()
                    .map_err(|_| Error::Node("corrupt period".into()))?,
            ),
            None => 0,
        },
    };
    Ok(inflation::QueryPeriodResponse { period }.encode_to_vec())
}

/// `-1.5` in JSON is `-1500000000000000000` in protobuf.
fn proto_decimal(text: &str) -> Result<String> {
    let corrupt = || Error::Node(format!("corrupt decimal {text:?}"));
    let digits = text.strip_prefix('-').unwrap_or(text);
    let (whole, fraction) = digits.split_once('.').unwrap_or((digits, ""));
    let all = format!("{whole}{fraction:0<18}");
    if whole.is_empty()
        || fraction.len() > 18
        || !all.bytes().all(|b| b.is_ascii_digit())
    {
        return Err(corrupt());
    }
    Ok(match all.trim_start_matches('0') {
        "" => "0".into(),
        number if text.starts_with('-') => format!("-{number}"),
        number => number.into(),
    })
}

/// Decodes the request of a query as Go does. The path names the type:
/// `/x.Query/Method` takes an `x.QueryMethodRequest`.
pub(crate) fn request<M: Message + Default>(
    path: &str,
    data: &[u8],
) -> Result<M> {
    let name = path.trim_start_matches('/').replace(".Query/", ".Query");
    let data = nibiru_node_tx::canonical(&format!("{name}Request"), data)
        .map_err(|e| sdk::invalid_request(e.msg))?;
    Ok(M::decode(&data[..]).map_err(sdk::invalid_request)?)
}

/// An address from a request, or why Go refuses it.
pub(crate) fn address(
    text: &str,
    prefix: &str,
) -> std::result::Result<Vec<u8>, String> {
    if text.trim().is_empty() {
        return Err("empty address string is not allowed".into());
    }
    let checked = CheckedHrpstring::new::<Bech32>(text)
        .map_err(|e| format!("decoding bech32 failed: {e}"))?;
    let found = checked.hrp().to_lowercase();
    if found != prefix {
        return Err(format!(
            "invalid Bech32 prefix; expected {prefix}, got {found}"
        ));
    }
    let address: Vec<u8> = checked.byte_iter().collect();
    if address.is_empty() || address.len() > 255 {
        let length = address.len();
        return Err(format!("address length {length} is outside 1 to 255"));
    }
    // The bech32 crate drops leftover bits without a check, and Go refuses them.
    // shortcut: use `nibiru_node_tx`'s decoder once it takes a prefix.
    if bech32::encode::<Bech32>(checked.hrp(), &address)
        .map_or(true, |same| !same.eq_ignore_ascii_case(text))
    {
        return Err("decoding bech32 failed: invalid incomplete group".into());
    }
    Ok(address)
}
