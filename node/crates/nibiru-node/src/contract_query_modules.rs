//! The queries of contracts about the modules that live in contracts, and the
//! records of x/bank and x/auth, as x/wasm/keeper/query_plugins.go and
//! `WasmAcceptedStargateQueries` answer them. A contract pays for each read, so
//! the reads are Go's, in Go's order.

use nibiru_node_ante::zero_gas_actors;
use nibiru_node_fees::{sdk::panicked, validate_denom, Bank, GasKv, NativeBank};
use nibiru_node_store::{store_key, Overlay};
use nibiru_node_types::{GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{
    self as wasm, keys, sdk, ChainQuery, Ctx, State, WasmHost,
};
use nibiru_std::cw::BankQuery;
use nibiru_std::proto::cosmos::base::v1beta1::DecCoin;
use nibiru_std::proto::cosmos::{auth::v1beta1 as auth, bank::v1beta1 as bank};
use nibiru_std::proto::nibiru::{epochs, inflation, sudo, tokenfactory};
use prost::Message;
use prost_types::{Duration, Timestamp};
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::json;

use crate::contract_query::json;
use crate::contract_query_staking::{distribution, staking};
use crate::evm_query::{self, Places};
use crate::mint::{EPOCHS, MINT};
use crate::queries::{
    self, address, from_json, from_proto, from_text, paginate, proto_decimal,
    request, PageRequest,
};
use crate::queries_gov as gov;
use crate::tx::go_json;
use crate::Error;

const TOKENFACTORY: &str = "x/tokenfactory";
const UNIBI: &str = "unibi";

/// One query: the state, and the meter that it pays from.
pub(crate) struct Query<'a> {
    pub host: &'a dyn Fn() -> wasm::Result<std::sync::Arc<WasmHost>>,
    pub ctx: &'a Ctx<'a>,
    pub store: &'a mut dyn KvWrite,
    pub gas: &'a mut dyn GasMeter,
}

impl Query<'_> {
    /// The contract that holds a module. Go looks it up without gas.
    pub fn contract(&self, role: &str) -> wasm::Result<Vec<u8>> {
        self.store.get(&keys::x_contract(role))?.ok_or_else(|| {
            wasm::Error::undefined(format!("no registered instance for {role}"))
        })
    }

    pub fn records(&self, role: &str) -> wasm::Result<Vec<u8>> {
        Ok(keys::contract_store(&self.contract(role)?))
    }

    pub fn kv(&mut self) -> GasKv<'_> {
        GasKv::new(self.store, self.gas)
    }

    /// Runs `call` on a state whose writes are dropped.
    pub fn run(
        &mut self,
        call: impl FnOnce(&WasmHost, &Ctx, &mut State) -> wasm::Result<Vec<u8>>,
    ) -> wasm::Result<Vec<u8>> {
        let host = (self.host)()?;
        let mut branch = Overlay::new(&*self.store as &dyn KvRead);
        let state = &mut State {
            store: &mut branch,
            gas: self.gas,
            events: &mut vec![],
        };
        call(&host, self.ctx, state)
    }

    /// Go's `QueryFixedContract`.
    fn role<T: DeserializeOwned>(
        &mut self,
        contract: &[u8],
        msg: &str,
    ) -> wasm::Result<T> {
        let answer = self.run(|host, ctx, state| {
            host.query_role_contract(ctx, state, contract, msg.as_bytes())
        })?;
        serde_json::from_slice(&answer)
            .map_err(|e| wasm::Error::undefined(e.to_string()))
    }

    /// Go looks for x-mint with gas, and does it again before it reads or
    /// queries the contract.
    fn mint(&mut self) -> wasm::Result<Vec<u8>> {
        let key = keys::x_contract(MINT);
        self.kv().get(&key)?;
        self.contract(MINT)
    }

    fn mint_query(
        &mut self,
        contract: &[u8],
        msg: &str,
    ) -> wasm::Result<String> {
        self.kv().get(&keys::x_contract(MINT))?;
        let answer: String = self.role(contract, msg).map_err(without_code)?;
        proto_decimal(&answer).map_err(plain)
    }

    fn supply_query(
        &mut self,
        contract: &[u8],
        name: &str,
    ) -> wasm::Result<String> {
        let supply = NativeBank.supply(&self.kv(), UNIBI)?.to_string();
        let msg = json!({ name: { "supply": supply } }).to_string();
        self.mint_query(contract, &msg)
    }
}

/// Go's errors without a code of their own, among them those of gRPC.
pub(crate) fn plain(error: Error) -> wasm::Error {
    match error {
        Error::OutOfGas => wasm::Error::OutOfGas,
        Error::Node(log) => wasm::Error::Store(log),
        Error::Abci {
            codespace,
            code,
            log,
        } if is_panic(&codespace, code) => wasm::Error::Panic(log),
        Error::Abci { log, .. } => wasm::Error::undefined(log),
    }
}

/// `fmt.Errorf` hides the code of the error in it.
fn without_code(error: wasm::Error) -> wasm::Error {
    match error {
        wasm::Error::Abci { .. } => wasm::Error::undefined(error.to_string()),
        error => error,
    }
}

/// An address that Go parses without a code of its own for the error. Only a
/// wrong length has one.
pub(crate) fn parse(text: &str, prefix: &str) -> wasm::Result<Vec<u8>> {
    address(text, prefix).map_err(|error| {
        if error.starts_with("address length") {
            return wasm::Error::new("sdk", 9, error);
        }
        wasm::Error::undefined(error)
    })
}

/// `None` is a query of the rest of the node.
pub(crate) fn answer(
    q: &mut Query,
    query: &ChainQuery,
) -> wasm::Result<Option<Vec<u8>>> {
    match query {
        ChainQuery::Staking(query) => staking(q, query).map(Some),
        ChainQuery::Distribution(query) => distribution(q, query).map(Some),
        ChainQuery::Bank(BankQuery::DenomMetadata { denom }) => {
            denom_metadata(q, denom).map(Some)
        }
        ChainQuery::Bank(BankQuery::AllDenomMetadata { pagination }) => {
            let page = pagination.as_ref().map(|page| PageRequest {
                key: page.key.as_ref().map(|key| key.to_vec()),
                limit: page.limit.into(),
                reverse: page.reverse,
                ..PageRequest::default()
            });
            all_denom_metadata(q, page).map(Some)
        }
        ChainQuery::Stargate { path, data } => match stargate(q, path, data)? {
            Some(answer) => json(path, &answer).map(Some),
            None => Ok(None),
        },
        _ => Ok(None),
    }
}

/// x/bank's metadata in the JSON of wasmvm.
#[derive(Serialize)]
struct Metadata {
    description: String,
    denom_units: Vec<DenomUnit>,
    base: String,
    display: String,
    name: String,
    symbol: String,
    uri: String,
    uri_hash: String,
}

#[derive(Serialize)]
struct DenomUnit {
    denom: String,
    exponent: u32,
    aliases: Vec<String>,
}

impl From<bank::Metadata> for Metadata {
    fn from(m: bank::Metadata) -> Self {
        let unit = |u: bank::DenomUnit| DenomUnit {
            denom: u.denom,
            exponent: u.exponent,
            aliases: u.aliases,
        };
        Metadata {
            description: m.description,
            denom_units: m.denom_units.into_iter().map(unit).collect(),
            base: m.base,
            display: m.display,
            name: m.name,
            symbol: m.symbol,
            uri: m.uri,
            uri_hash: m.uri_hash,
        }
    }
}

fn metadata(q: &mut Query, denom: &str) -> wasm::Result<Option<bank::Metadata>> {
    let key = store_key("bank", &[&[1], denom.as_bytes()].concat());
    let record = q.kv().get(&key)?;
    record.map(|r| from_proto(&r)).transpose().map_err(plain)
}

fn denom_metadata(q: &mut Query, denom: &str) -> wasm::Result<Vec<u8>> {
    #[derive(Serialize)]
    struct Response {
        metadata: Metadata,
    }
    if denom.is_empty() {
        return Err(wasm::Error::Panic("empty denom".into()));
    }
    let metadata = metadata(q, denom)?
        .ok_or_else(|| sdk::NOT_FOUND.wrap(denom.to_string()))?
        .into();
    Ok(go_json(&Response { metadata }).into_bytes())
}

fn all_denom_metadata(
    q: &mut Query,
    page: Option<PageRequest>,
) -> wasm::Result<Vec<u8>> {
    #[derive(Serialize)]
    struct Response {
        metadata: Vec<Metadata>,
        #[serde(skip_serializing_if = "Option::is_none")]
        next_key: Option<nibiru_std::cw::Binary>,
    }
    let prefix = store_key("bank", &[1]);
    let (metadata, page) = paginate(&q.kv(), &prefix, page, |_, value| {
        from_proto::<bank::Metadata>(value).map(|m| Some(m.into()))
    })
    .map_err(|error| match error {
        // The one page that Go panics on stops the contract too.
        Error::Abci {
            codespace,
            code,
            log,
        } if is_panic(&codespace, code) => wasm::Error::Panic(log),
        error => sdk::INVALID_REQUEST.wrap(error.to_string()),
    })?;
    let next_key = page.map(|page| page.next_key).filter(|k| !k.is_empty());
    let next_key = next_key.map(|key| key.to_vec().into());
    Ok(go_json(&Response { metadata, next_key }).into_bytes())
}

fn is_panic(space: &str, number: u32) -> bool {
    matches!(panicked(""), nibiru_node_fees::Error::Abci { codespace, code, .. }
        if codespace == space && code == number)
}

/// The response message of a gRPC query, or `None` for a path that is not here.
///
/// shortcut: Go's list also has x/ibc and x/devgas, which leave both nodes.
fn stargate(
    q: &mut Query,
    path: &str,
    data: &[u8],
) -> wasm::Result<Option<Vec<u8>>> {
    let undefined = |text: String| wasm::Error::undefined(text);
    let (service, method) = path.rsplit_once('/').unwrap_or_default();
    Ok(Some(match (service, method) {
        ("/cosmos.auth.v1beta1.Query", "Params") => {
            let record = q.kv().get(&store_key("acc", &[0]))?;
            let params = from_proto(&record.unwrap_or_default());
            let params = Some(params.map_err(plain)?);
            auth::QueryParamsResponse { params }.encode_to_vec()
        }
        ("/cosmos.bank.v1beta1.Query", "Params") => {
            let record = q.kv().get(&store_key("bank", &[5]))?;
            let params = from_proto(&record.unwrap_or_default());
            let params = Some(params.map_err(plain)?);
            bank::QueryParamsResponse { params }.encode_to_vec()
        }
        ("/cosmos.bank.v1beta1.Query", "DenomMetadata") => {
            let bank::QueryDenomMetadataRequest { denom } =
                request(data).map_err(plain)?;
            validate_denom(&denom).map_err(undefined)?;
            let metadata = metadata(q, &denom)?.ok_or_else(|| {
                undefined(format!("client metadata for denom {denom}"))
            })?;
            let metadata = Some(metadata);
            bank::QueryDenomMetadataResponse { metadata }.encode_to_vec()
        }
        ("/cosmos.gov.v1.Query", "Proposal" | "Vote" | "Params") => {
            let records = q.records(crate::gov::GOV)?;
            gov::one(&q.kv(), &records, method, data)?
        }
        ("/eth.evm.v1.Query", _) => {
            // shortcut: EthCall and EstimateGas, and the balance of a token,
            // are refused until the EVM can charge a contract for its reads.
            let places = Places::find(&*q.store)?;
            return evm_query::read(&q.kv(), &places, method, data)
                .map_err(plain);
        }
        ("/nibiru.epochs.v1.Query", "EpochInfos") => epoch_infos(q)?,
        ("/nibiru.epochs.v1.Query", "CurrentEpoch") => current_epoch(q, data)?,
        ("/nibiru.inflation.v1.Query", _) => return mint(q, method),
        ("/nibiru.sudo.v1.Query", "QueryZeroGasActors") => {
            let contract = q.contract("x/sudo")?;
            let actors = Some(zero_gas_actors(&q.kv(), Some(&contract))?);
            sudo::QueryZeroGasActorsResponse { actors }.encode_to_vec()
        }
        ("/nibiru.tokenfactory.v1.Query", _) => {
            return tokenfactory(q, method, data)
        }
        _ => return Ok(None),
    }))
}

fn mint(q: &mut Query, method: &str) -> wasm::Result<Option<Vec<u8>>> {
    let coin = |amount| {
        let denom = UNIBI.into();
        Some(DecCoin { denom, amount })
    };
    Ok(Some(match method {
        "Params" => {
            q.mint()?;
            queries::inflation_params(&q.kv()).map_err(plain)?
        }
        "Period" => {
            q.mint()?;
            queries::inflation_period(&q.kv()).map_err(plain)?
        }
        "SkippedEpochs" => {
            q.mint()?;
            queries::inflation_skipped_epochs(&q.kv()).map_err(plain)?
        }
        "EpochMintProvision" => {
            let contract = q.mint()?;
            let amount =
                q.mint_query(&contract, r#"{"epoch_mint_provision":{}}"#)?;
            inflation::QueryEpochMintProvisionResponse {
                epoch_mint_provision: coin(amount),
            }
            .encode_to_vec()
        }
        "InflationRate" => {
            let contract = q.mint()?;
            let inflation_rate = q.supply_query(&contract, "inflation_rate")?;
            inflation::QueryInflationRateResponse { inflation_rate }
                .encode_to_vec()
        }
        "CirculatingSupply" => {
            let contract = q.mint()?;
            let amount = q.supply_query(&contract, "circulating_supply")?;
            inflation::QueryCirculatingSupplyResponse {
                circulating_supply: coin(amount),
            }
            .encode_to_vec()
        }
        _ => return Ok(None),
    }))
}

fn tokenfactory(
    q: &mut Query,
    method: &str,
    data: &[u8],
) -> wasm::Result<Option<Vec<u8>>> {
    #[derive(Deserialize)]
    struct Params {
        #[serde(deserialize_with = "from_text")]
        denom_creation_gas_consume: u64,
    }
    Ok(Some(match method {
        "Params" => {
            let key = [&q.records(TOKENFACTORY)?[..], b"params"].concat();
            let record = q.kv().get(&key)?.unwrap_or_default();
            let params: Params = from_json(&record).map_err(plain)?;
            let params = Some(tokenfactory::ModuleParams {
                denom_creation_gas_consume: params.denom_creation_gas_consume,
            });
            tokenfactory::QueryParamsResponse { params }.encode_to_vec()
        }
        "DenomInfo" => {
            let tokenfactory::QueryDenomInfoRequest { denom } =
                request(data).map_err(plain)?;
            let parts: Vec<_> = denom.split('/').collect();
            if !matches!(parts[..], ["tf", creator, name]
                if !creator.is_empty() && !name.is_empty())
            {
                let text = format!("denom format error: {denom}");
                return Err(wasm::Error::undefined(text));
            }
            let records = q.records(TOKENFACTORY)?;
            let key = [&records[..], b"\0\x06admins", denom.as_bytes()];
            let admin = q.kv().get(&key.concat())?.ok_or_else(|| {
                let text = "failed to find admin for denom";
                let text = format!("denom not found: {denom}: {text}");
                wasm::Error::new("tokenfactory", 10, text)
            })?;
            let admin = from_json(&admin).map_err(plain)?;
            let metadata = Some(metadata(q, &denom)?.unwrap_or_default());
            tokenfactory::QueryDenomInfoResponse { admin, metadata }
                .encode_to_vec()
        }
        "Denoms" => {
            let tokenfactory::QueryDenomsRequest { creator } =
                request(data).map_err(plain)?;
            if creator.is_empty() {
                let text = "empty creator address: invalid creator";
                return Err(wasm::Error::new("tokenfactory", 4, text));
            }
            let contract = q.contract(TOKENFACTORY)?;
            let creator = go_json(&creator);
            let msg = format!(r#"{{"denoms":{{"creator":{creator}}}}}"#);
            let denoms = q.role(&contract, &msg)?;
            tokenfactory::QueryDenomsResponse { denoms }.encode_to_vec()
        }
        _ => return Ok(None),
    }))
}

/// A schedule of x-epochs. Its times are nanoseconds and can be before 1970.
#[derive(Deserialize)]
struct Epoch {
    identifier: String,
    #[serde(deserialize_with = "from_text")]
    start_time_ns: i128,
    #[serde(deserialize_with = "from_text")]
    duration_ns: i64,
    #[serde(deserialize_with = "from_text")]
    current_epoch: u64,
    #[serde(deserialize_with = "from_text")]
    current_epoch_start_time_ns: i128,
    epoch_counting_started: bool,
    #[serde(deserialize_with = "from_text")]
    current_epoch_start_height: i64,
}

const EPOCHS_MAP: &[u8] = b"\0\x06epochs";

fn current_epoch(q: &mut Query, data: &[u8]) -> wasm::Result<Vec<u8>> {
    let epochs::QueryCurrentEpochRequest { identifier } =
        request(data).map_err(plain)?;
    let records = q.records(EPOCHS)?;
    let key = [&records[..], EPOCHS_MAP, identifier.as_bytes()].concat();
    let record = q.kv().get(&key)?.ok_or_else(|| {
        let text = format!("epoch with identifier {identifier} not found");
        wasm::Error::undefined(text)
    })?;
    let Epoch { current_epoch, .. } = from_json(&record).map_err(plain)?;
    Ok(epochs::QueryCurrentEpochResponse { current_epoch }.encode_to_vec())
}

/// Go walks over every record of the contract, and the caller pays for all.
fn epoch_infos(q: &mut Query) -> wasm::Result<Vec<u8>> {
    let corrupt = || wasm::Error::Store("corrupt x-epochs time".into());
    let time = |nanos: i128| {
        let nano = 1_000_000_000;
        Ok::<_, wasm::Error>(Some(Timestamp {
            seconds: i64::try_from(nanos.div_euclid(nano))
                .map_err(|_| corrupt())?,
            nanos: nanos.rem_euclid(nano) as i32,
        }))
    };
    let records = q.records(EPOCHS)?;
    let end = keys::prefix_end(&records);
    let mut epochs = vec![];
    for row in q.kv().range(Some(&records), Some(&end), false)? {
        let (key, value) = row?;
        if !key[records.len()..].starts_with(EPOCHS_MAP) {
            continue;
        }
        let e: Epoch = from_json(&value).map_err(plain)?;
        epochs.push(epochs::EpochInfo {
            identifier: e.identifier,
            start_time: time(e.start_time_ns)?,
            duration: Some(nanos(e.duration_ns)),
            current_epoch: e.current_epoch,
            current_epoch_start_time: time(e.current_epoch_start_time_ns)?,
            epoch_counting_started: e.epoch_counting_started,
            current_epoch_start_height: e.current_epoch_start_height,
        });
    }
    Ok(epochs::QueryEpochInfosResponse { epochs }.encode_to_vec())
}

pub(crate) fn nanos(all: i64) -> Duration {
    Duration {
        seconds: all / 1_000_000_000,
        nanos: (all % 1_000_000_000) as i32,
    }
}
