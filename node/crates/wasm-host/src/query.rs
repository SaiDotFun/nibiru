//! Queries that contracts make:
//! x/wasm/keeper/{query_plugins,module_kv,x_contract_query}.go.

use std::collections::BTreeMap;

use nibiru_node_fees::{GasKv, TxGas};
use nibiru_node_store::store_key;
use nibiru_node_types::{GasMeter, KvRead, KvWrite};
use nibiru_std::cw::{
    BankQuery, Binary, ContractResult, DistributionQuery, PageRequest,
    StakingQuery, SystemError, SystemResult,
};
use serde::Serialize;
use serde_json::value::RawValue;

use crate::error::{no_such_code, no_such_contract, sdk, wasm, Error, Result};
use crate::gojson::{self, object, Bytes, Raw};
use crate::host::{Branch, Ctx, State, WasmHost};
use crate::{address, keys, wire};

/// A query that the rest of the node answers.
#[derive(Clone, Debug, PartialEq)]
pub enum ChainQuery {
    Bank(BankQuery),
    Staking(StakingQuery),
    Distribution(DistributionQuery),
    Stargate { path: String, data: Vec<u8> },
}

object! {
    XContract { role: String, }
    Request = "wvm.QueryRequest" {
        bank: Option<Bank>,
        custom: Raw,
        ibc: Option<Ibc>,
        staking: Option<Staking>,
        stargate: Option<Stargate>,
        wasm: Option<Wasm>,
        distribution: Option<Distribution>,
    }
    Bank = "wvm.BankQuery" {
        supply: Option<Supply>,
        balance: Option<Balance>,
        all_balances: Option<AllBalances>,
        denom_metadata: Option<DenomMetadata>,
        all_denom_metadata: Option<AllDenomMetadata>,
    }
    Supply = "wvm.SupplyQuery" { denom: String, }
    Balance = "wvm.BalanceQuery" { address: String, denom: String, }
    AllBalances = "wvm.AllBalancesQuery" { address: String, }
    DenomMetadata = "wvm.DenomMetadataQuery" { denom: String, }
    AllDenomMetadata = "wvm.AllDenomMetadataQuery" { pagination: Option<Page>, }
    Page = "wvm.PageRequest" { key: Option<Bytes>, limit: u32, reverse: bool, }
    /// Not supported, but its types are checked as in Go.
    Ibc = "wvm.IBCQuery" {
        port_id: Option<PortIDQuery>,
        list_channels: Option<ListChannelsQuery>,
        channel: Option<ChannelQuery>,
    }
    PortIDQuery {}
    ListChannelsQuery { port_id: String, }
    ChannelQuery { port_id: String, channel_id: String, }
    Staking = "wvm.StakingQuery" {
        all_validators: Option<AllValidatorsQuery>,
        validator: Option<Validator>,
        all_delegations: Option<AllDelegations>,
        delegation: Option<Delegation>,
        bonded_denom: Option<BondedDenom>,
    }
    AllValidatorsQuery {}
    Validator = "wvm.ValidatorQuery" { address: String, }
    AllDelegations = "wvm.AllDelegationsQuery" { delegator: String, }
    Delegation = "wvm.DelegationQuery" { delegator: String, validator: String, }
    BondedDenom = "struct {}" {}
    Distribution = "wvm.DistributionQuery" {
        delegator_withdraw_address: Option<DelegatorWithdrawAddressQuery>,
        delegation_rewards: Option<DelegationRewardsQuery>,
        delegation_total_rewards: Option<DelegationTotalRewardsQuery>,
        delegator_validators: Option<DelegatorValidatorsQuery>,
    }
    DelegatorWithdrawAddressQuery { delegator_address: String, }
    DelegationRewardsQuery {
        delegator_address: String,
        validator_address: String,
    }
    DelegationTotalRewardsQuery { delegator_address: String, }
    DelegatorValidatorsQuery { delegator_address: String, }
    Stargate = "wvm.StargateQuery" { path: String, data: Bytes, }
    Wasm = "wvm.WasmQuery" {
        smart: Option<Smart>,
        raw: Option<RawKey>,
        contract_info: Option<Contract>,
        code_info: Option<Code>,
    }
    Smart = "wvm.SmartQuery" { contract_addr: String, msg: Bytes, }
    RawKey = "wvm.RawQuery" { contract_addr: String, key: Option<Bytes>, }
    Contract = "wvm.ContractInfoQuery" { contract_addr: String, }
    Code = "wvm.CodeInfoQuery" { code_id: u64, }
}

/// The first set field decides, in the Go node's order.
fn bank_query(query: Bank) -> Option<BankQuery> {
    Some(if let Some(AllBalances { address }) = query.all_balances {
        BankQuery::AllBalances { address }
    } else if let Some(Balance { address, denom }) = query.balance {
        BankQuery::Balance { address, denom }
    } else if let Some(Supply { denom }) = query.supply {
        BankQuery::Supply { denom }
    } else if let Some(DenomMetadata { denom }) = query.denom_metadata {
        BankQuery::DenomMetadata { denom }
    } else {
        let pagination = query.all_denom_metadata?.pagination;
        BankQuery::AllDenomMetadata {
            pagination: pagination.map(|page| PageRequest {
                key: page.key.map(|key| Binary(key.0)),
                limit: page.limit,
                reverse: page.reverse,
            }),
        }
    })
}

fn staking_query(query: Staking) -> Option<StakingQuery> {
    Some(if query.bonded_denom.is_some() {
        StakingQuery::BondedDenom {}
    } else if query.all_validators.is_some() {
        StakingQuery::AllValidators {}
    } else if let Some(Validator { address }) = query.validator {
        StakingQuery::Validator { address }
    } else if let Some(AllDelegations { delegator }) = query.all_delegations {
        StakingQuery::AllDelegations { delegator }
    } else {
        let Delegation {
            delegator,
            validator,
        } = query.delegation?;
        StakingQuery::Delegation {
            delegator,
            validator,
        }
    })
}

fn distribution_query(query: Distribution) -> Option<DistributionQuery> {
    Some(if let Some(q) = query.delegator_withdraw_address {
        let delegator_address = q.delegator_address;
        DistributionQuery::DelegatorWithdrawAddress { delegator_address }
    } else if let Some(q) = query.delegation_rewards {
        DistributionQuery::DelegationRewards {
            delegator_address: q.delegator_address,
            validator_address: q.validator_address,
        }
    } else if let Some(q) = query.delegation_total_rewards {
        let delegator_address = q.delegator_address;
        DistributionQuery::DelegationTotalRewards { delegator_address }
    } else {
        let delegator_address = query.delegator_validators?.delegator_address;
        DistributionQuery::DelegatorValidators { delegator_address }
    })
}

#[derive(Serialize)]
struct ContractInfoResponse {
    code_id: u64,
    creator: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    admin: String,
    pinned: bool,
    #[serde(skip_serializing_if = "String::is_empty")]
    ibc_port: String,
}

#[derive(Serialize)]
struct CodeInfoResponse {
    code_id: u64,
    creator: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    checksum: String,
}

fn unsupported(kind: &str) -> Error {
    let kind = kind.to_string();
    Error::undefined(format!("unsupported request: {kind}"))
        .with_system(SystemError::UnsupportedRequest { kind })
}

fn parse_address(text: &str) -> Result<Vec<u8>> {
    address::decode(text)
        .map_err(|_| sdk::INVALID_ADDRESS.wrap(text.to_string()))
}

/// Answers a custom query of a contract that has a role: the address of the
/// contract with another role, or null. Any other contract gets `None`.
fn role_query(
    state: &mut State,
    caller: &[u8],
    query: &Request,
) -> Result<Option<Vec<u8>>> {
    let Some(query) = &query.custom.0 else {
        return Ok(None);
    };
    // Go looks up the caller's role without gas. An empty role is none.
    let role = state.store.get(&keys::x_role(caller))?.unwrap_or_default();
    if role.is_empty() {
        return Ok(None);
    }
    let fields = serde_json::from_str::<BTreeMap<String, &RawValue>>(query);
    let fields = fields.unwrap_or_default();
    let query = match fields.get("x_contract") {
        Some(query) if fields.len() == 1 => query,
        // The queries that Go answers for single roles are not ported yet.
        _ => {
            let role = String::from_utf8_lossy(&role);
            return Err(unsupported(&format!("custom query for {role}")));
        }
    };
    let query: XContract =
        gojson::from_slice(query.get().as_bytes()).map_err(Error::undefined)?;
    let address = GasKv::new(&mut *state.store, &mut *state.gas)
        .get(&keys::x_contract(&query.role))?;
    Ok(Some(wire::to_json(&address.map(|a| address::encode(&a)))))
}

impl WasmHost {
    /// Answers one query with its own gas limit. A failure becomes the
    /// redacted answer, unless it must stop the calling contract too.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn query_from_contract(
        &self,
        ctx: &Ctx,
        caller: &[u8],
        store: &mut dyn Branch,
        gas: &mut dyn GasMeter,
        request: &[u8],
        gas_limit: u64,
        local: bool,
    ) -> Result<SystemResult<ContractResult<Binary>>> {
        let query: Request = match gojson::from_slice(request) {
            Ok(query) => query,
            Err(error) => {
                return Ok(SystemResult::Err(SystemError::InvalidRequest {
                    error,
                    request: request.into(),
                }))
            }
        };
        let mut limited = TxGas::finite(gas_limit);
        let result = if local {
            Err(sdk::UNAUTHORIZED
                .wrap("fixed contract query cannot call into the chain"))
        } else {
            let state = &mut State {
                store,
                gas: &mut limited,
                events: &mut Vec::new(),
            };
            match role_query(state, caller, &query) {
                Ok(None) => self.answer(ctx, state, query),
                Ok(Some(answer)) => Ok(answer),
                Err(error) => Err(error),
            }
        };
        gas.consume(limited.used())?;
        Ok(match result {
            Ok(data) => SystemResult::Ok(ContractResult::Ok(data.into())),
            Err(Error::Abci {
                system: Some(error),
                ..
            }) => SystemResult::Err(*error),
            Err(error) => match error.redacted() {
                Some(text) => SystemResult::Ok(ContractResult::Err(text)),
                None => return Err(error),
            },
        })
    }

    fn answer(
        &self,
        ctx: &Ctx,
        state: &mut State,
        query: Request,
    ) -> Result<Vec<u8>> {
        let query = if let Some(query) = query.bank {
            bank_query(query)
                .map(ChainQuery::Bank)
                .ok_or_else(|| unsupported("unknown BankQuery variant"))?
        } else if query.custom.0.is_some() {
            return Err(unsupported("custom"));
        } else if query.ibc.is_some() {
            return Err(unsupported("unknown IBCQuery variant"));
        } else if let Some(query) = query.staking {
            staking_query(query)
                .map(ChainQuery::Staking)
                .ok_or_else(|| unsupported("unknown Staking variant"))?
        } else if let Some(Stargate { path, data }) = query.stargate {
            ChainQuery::Stargate { path, data: data.0 }
        } else if let Some(query) = query.wasm {
            return self.answer_wasm(ctx, state, query);
        } else if let Some(query) = query.distribution {
            distribution_query(query)
                .map(ChainQuery::Distribution)
                .ok_or_else(|| unsupported("unknown distribution query"))?
        } else {
            return Err(Error::undefined("unknown system error")
                .with_system(SystemError::Unknown {}));
        };
        self.chain.query(ctx, state.store, state.gas, &query)
    }

    fn answer_wasm(
        &self,
        ctx: &Ctx,
        state: &mut State,
        query: Wasm,
    ) -> Result<Vec<u8>> {
        if let Some(Smart { contract_addr, msg }) = query.smart {
            let contract = parse_address(&contract_addr)?;
            if !gojson::is_valid(&msg.0) {
                return Err(wasm::INVALID.wrap("json msg"));
            }
            self.query_smart(ctx, state, &contract, &msg.0)
        } else if let Some(RawKey { contract_addr, key }) = query.raw {
            let contract = parse_address(&contract_addr)?;
            let Some(key) = key else { return Ok(vec![]) };
            let key =
                [keys::contract_store(&contract).as_slice(), &key.0].concat();
            Ok(state.kv().get(&key)?.unwrap_or_default())
        } else if let Some(Contract { contract_addr }) = query.contract_info {
            let contract = parse_address(&contract_addr)?;
            let info = self
                .contract_info(state, &contract)?
                .ok_or_else(|| no_such_contract(&contract_addr))?;
            Ok(wire::to_json(&ContractInfoResponse {
                code_id: info.code_id,
                creator: info.creator,
                admin: info.admin,
                pinned: self.is_pinned(state, info.code_id)?,
                ibc_port: info.ibc_port_id,
            }))
        } else if let Some(Code { code_id }) = query.code_info {
            if code_id == 0 {
                return Err(wasm::EMPTY.wrap("code id"));
            }
            let info = self
                .code_info(state, code_id)?
                .ok_or_else(|| no_such_code(code_id))?;
            Ok(wire::to_json(&CodeInfoResponse {
                code_id,
                creator: info.creator,
                checksum: hex::encode(info.code_hash),
            }))
        } else {
            Err(unsupported("unknown WasmQuery variant"))
        }
    }
}

const KV_VERSION: u8 = 1;
const MAX_KV_KEYS: usize = 2048;
const MAX_KV_REQUEST: usize = 64 << 10;
const MAX_KV_RESPONSE: usize = 1 << 20;
const KV_RESPONSE_HEADER: usize = 4; // version, continuation flag, u16 count
const KV_RESULT_HEADER: usize = 5; // presence status, u32 value length

/// Stores contracts may read directly. Positions are stable wire IDs.
const KV_MODULES: [Option<&str>; 4] =
    [None, Some("bank"), Some("staking"), Some("slashing")];

/// The binary module read. A request is a version byte, then groups of
/// `(module, u16 count, count * (u16 length, key))`, big endian.
pub(crate) fn module_kv_read(
    store: &dyn KvRead,
    gas: &mut dyn GasMeter,
    request: &[u8],
    gas_limit: u64,
) -> Result<Vec<u8>> {
    let mut limited = TxGas::finite(gas_limit);
    let mut view = nibiru_node_store::Overlay::new(store);
    let result = read_module_keys(&mut view, &mut limited, request);
    gas.consume(limited.used())?;
    match result {
        Err(Error::Abci { .. }) => {
            Err(Error::undefined("module KV read failed"))
        }
        result => result,
    }
}

fn read_module_keys(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    request: &[u8],
) -> Result<Vec<u8>> {
    gas.consume(request.len() as u64 + 1)?;
    // Validate everything before reading, even keys past a continuation.
    let keys = parse_module_keys(request)
        .ok_or_else(|| Error::undefined("invalid module KV request"))?;
    gas.consume(KV_RESPONSE_HEADER as u64)?;
    let mut response = vec![KV_VERSION, 0, 0, 0];
    let mut count = keys.len();
    for (i, (module, key)) in keys.into_iter().enumerate() {
        let value = GasKv::new(store, gas).get(&store_key(module, key))?;
        let bytes = value.as_deref().unwrap_or_default();
        let room = |used: usize| MAX_KV_RESPONSE - used - KV_RESULT_HEADER;
        if bytes.len() > room(KV_RESPONSE_HEADER) {
            return Err(Error::undefined(
                "module KV value exceeds response limit",
            ));
        }
        if response.len() + KV_RESULT_HEADER > MAX_KV_RESPONSE
            || bytes.len() > room(response.len())
        {
            // The contract asks again from the first key without an answer.
            response[1] = 1;
            count = i;
            break;
        }
        gas.consume((KV_RESULT_HEADER + bytes.len()) as u64)?;
        response.push(value.is_none() as u8);
        response.extend((bytes.len() as u32).to_be_bytes());
        response.extend(bytes);
    }
    response[2..4].copy_from_slice(&(count as u16).to_be_bytes());
    Ok(response)
}

fn parse_module_keys(request: &[u8]) -> Option<Vec<(&'static str, &[u8])>> {
    let (version, mut rest) = request.split_first()?;
    if *version != KV_VERSION
        || rest.is_empty()
        || request.len() > MAX_KV_REQUEST
    {
        return None;
    }
    let mut keys = vec![];
    while !rest.is_empty() {
        let (header, tail) = rest.split_at_checked(3)?;
        let module = (*KV_MODULES.get(header[0] as usize)?)?;
        let count = u16::from_be_bytes([header[1], header[2]]) as usize;
        if count == 0 || count > MAX_KV_KEYS - keys.len() {
            return None;
        }
        rest = tail;
        for _ in 0..count {
            let (len, tail) = rest.split_at_checked(2)?;
            let len = u16::from_be_bytes([len[0], len[1]]) as usize;
            let (key, tail) = tail.split_at_checked(len).filter(|_| len > 0)?;
            keys.push((module, key));
            rest = tail;
        }
    }
    Some(keys)
}

#[cfg(test)]
mod tests {
    use nibiru_node_store::Overlay;
    use nibiru_node_types::MemStore;

    use super::*;

    #[test]
    fn contracts_with_a_role_find_each_other() {
        let (slashing, staking) = ([1; 32], [2; 32]);
        let mut store = MemStore::default();
        store.set(&keys::x_role(&slashing), b"x/slashing").unwrap();
        store.set(&keys::x_contract("x/staking"), &staking).unwrap();
        store.set(&keys::x_role(&[3; 32]), b"").unwrap();
        let ask = |caller: &[u8], query: &str| {
            let request = format!(r#"{{"custom":{query}}}"#);
            let request = gojson::from_slice(request.as_bytes()).unwrap();
            let mut gas = TxGas::finite(1_000_000);
            let state = &mut State {
                store: &mut Overlay::new(&store),
                gas: &mut gas,
                events: &mut vec![],
            };
            let answer = role_query(state, caller, &request);
            let answer =
                answer.map(|a| a.map(|a| String::from_utf8(a).unwrap()));
            (answer.map_err(|e| e.to_string()), gas.used())
        };
        let query = |role| format!(r#"{{"x_contract":{{"role":"{role}"}}}}"#);

        // A read costs 1000 gas, and 3 for each byte of key and value.
        let address = format!("\"{}\"", address::encode(&staking));
        let bytes = 1 + "x/staking".len() as u64 + 32;
        let found = ask(&slashing, &query("x/staking"));
        assert_eq!(found, (Ok(Some(address)), 1000 + 3 * bytes));
        let bytes = 1 + "x/gov".len() as u64;
        let missing = ask(&slashing, &query("x/gov"));
        assert_eq!(missing, (Ok(Some("null".into())), 1000 + 3 * bytes));

        // Without a role the query goes on, and is refused like any other.
        assert_eq!(ask(&staking, &query("x/staking")), (Ok(None), 0));
        assert_eq!(ask(&[3; 32], &query("x/staking")), (Ok(None), 0));
        let two = r#"{"x_contract":{"role":"x/staking"},"other":{}}"#;
        for other in [two, r#"{"other":{}}"#, "[]"] {
            let (answer, gas) = ask(&slashing, other);
            let error = answer.unwrap_err();
            assert!(error.contains("custom query for x/slashing"), "{error}");
            assert_eq!(gas, 0);
        }
        assert!(ask(&slashing, r#"{"x_contract":{"role":5}}"#).0.is_err());

        // Go's rules: only the outer key is exact, the last repeated value
        // counts, unknown fields are skipped, and null is an empty role.
        for same in [
            r#"{"x_contract":{"ROLE":"x/staking","more":[1]}}"#,
            r#"{"x_contract":{"role":"x/gov","role":"x/staking"}}"#,
            r#"{"x_contract":5,"x_contract":{"role":"x/staking"}}"#,
        ] {
            assert_eq!(ask(&slashing, same), found, "{same}");
        }
        let empty = ask(&slashing, r#"{"x_contract":null}"#);
        assert_eq!(empty, (Ok(Some("null".into())), 1000 + 3));
        assert!(ask(&slashing, r#"{"X_contract":{}}"#).0.is_err());
    }

    #[test]
    fn module_reads_return_presence_and_stop_at_the_size_limit() {
        let mut store = MemStore::default();
        store.set(&store_key("bank", b"a"), &[7; 600_000]).unwrap();
        store.set(&store_key("bank", b"e"), b"").unwrap();
        let read = |request: &[u8]| {
            module_kv_read(
                &store,
                &mut TxGas::finite(u64::MAX),
                request,
                u64::MAX,
            )
        };

        let request = [1, 1, 0, 2, 0, 1, b'e', 0, 1, b'x'];
        assert_eq!(
            read(&request).unwrap(),
            [1, 0, 0, 2, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0]
        );

        let twice = [1, 1, 0, 2, 0, 1, b'a', 0, 1, b'a'];
        assert_eq!(read(&twice).unwrap()[..4], [1, 1, 0, 1]);

        for bad in [
            &[1][..],
            &[2, 1, 0, 1, 0, 1, b'a'],
            &[1, 0, 0, 1, 0, 1, b'a'],
            &[1, 4, 0, 1, 0, 1, b'a'],
            &[1, 1, 0, 0],
            &[1, 1, 0, 1, 0, 0],
            &[1, 1, 0, 1, 0, 2, b'a'],
            &[1, 1, 0, 1, 0, 1, b'a', 9],
        ] {
            assert!(read(bad).is_err(), "{bad:?}");
        }
    }
}
