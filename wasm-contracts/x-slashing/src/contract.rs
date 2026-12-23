use bech32::{FromBase32, ToBase32, Variant};
use nibiru_std::cw::{
    to_json_binary, Binary, Deps, DepsMut, Env, HexBinary, Int64, MessageInfo,
    Order, Reply, Response, StdResult,
};
use nibiru_std::cw_state::Bound;

use crate::error::ContractError;
use crate::evidence;
use crate::liveness;
use crate::msg::{
    EvidenceResponse, ExecuteMsg, GenesisSigningInfo, InstantiateMsg, QueryMsg,
    SigningInfoResponse, SudoMsg,
};
use crate::staking::{self, HostQuery, StakingExecute, StakingQuery, UnjailInfo};
use crate::state::{
    flip_slot, missed_slots, ConsAddress, Running, Work, ADDRESS_LEN, AUTHORITY,
    EVIDENCE, INFO, PARAMS,
};

const CONSENSUS_PREFIX: &str = "nibivalcons";
const DEFAULT_LIMIT: u32 = 100;
const MAX_LIMIT: u32 = 1_000;

pub fn cons_address(address: &[u8]) -> Result<ConsAddress, ContractError> {
    address.try_into().map_err(|_| {
        ContractError::InvalidAddress(HexBinary::from(address).to_hex())
    })
}

pub fn bech32_address(address: &ConsAddress) -> String {
    bech32::encode(CONSENSUS_PREFIX, address.to_base32(), Variant::Bech32)
        .expect("the prefix is valid")
}

fn parse_bech32(text: &str) -> Result<ConsAddress, ContractError> {
    let invalid = || ContractError::InvalidAddress(text.to_string());
    let (prefix, words, variant) = bech32::decode(text).map_err(|_| invalid())?;
    if prefix != CONSENSUS_PREFIX || variant != Variant::Bech32 {
        return Err(invalid());
    }
    let bytes = Vec::<u8>::from_base32(&words).map_err(|_| invalid())?;
    <[u8; ADDRESS_LEN]>::try_from(bytes).map_err(|_| invalid())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(
    deps: DepsMut<HostQuery>,
    _: Env,
    info: MessageInfo,
    msg: InstantiateMsg,
) -> Result<Response, ContractError> {
    reject_funds(&info)?;
    msg.params.validate()?;
    PARAMS.save(deps.storage, &msg.params)?;
    deps.api.addr_validate(&msg.authority)?;
    AUTHORITY.save(deps.storage, &msg.authority)?;
    for record in msg.signing_infos {
        import_signing_info(deps.storage, record)?;
    }
    for item in msg.evidence {
        EVIDENCE.save(deps.storage, &evidence::hash(&item)?, &item)?;
    }
    Ok(Response::new())
}

/// The counter must equal the number of missed slots. Later blocks rely on it
/// to skip reading the window of a validator without misses.
fn import_signing_info(
    storage: &mut dyn nibiru_std::cw::Storage,
    record: GenesisSigningInfo,
) -> Result<(), ContractError> {
    let address = cons_address(&record.consensus_address)?;
    let mut slots: Vec<i64> =
        record.missed_slots.iter().map(|slot| slot.i64()).collect();
    slots.sort_unstable();
    slots.dedup();
    let reason = if slots.first().is_some_and(|slot| *slot < 0) {
        "negative window slot"
    } else if record.info.index_offset.i64() < 0 {
        "negative index offset"
    } else if record.info.missed_blocks_counter.i64() != slots.len() as i64 {
        "missed blocks counter does not match the window"
    } else if INFO.has(storage, &address) {
        "duplicate validator"
    } else {
        for slot in slots {
            flip_slot(storage, &address, slot);
        }
        return Ok(INFO.save(storage, &address, &record.info)?);
    };
    Err(ContractError::InvalidRecord {
        address: bech32_address(&address),
        reason,
    })
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn sudo(
    deps: DepsMut<HostQuery>,
    env: Env,
    msg: SudoMsg,
) -> Result<Response, ContractError> {
    match msg {
        SudoMsg::BeginBlock {
            votes,
            evidence,
            evidence_max_age,
        } => liveness::begin_block(
            deps,
            env,
            Work {
                votes,
                evidence,
                evidence_max_age,
            },
        ),
    }
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn reply(
    deps: DepsMut<HostQuery>,
    env: Env,
    reply: Reply,
) -> Result<Response, ContractError> {
    liveness::after_slash(deps, env, reply)
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn execute(
    deps: DepsMut<HostQuery>,
    env: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> Result<Response, ContractError> {
    reject_funds(&info)?;
    match msg {
        ExecuteMsg::Unjail {} => unjail(deps, env, info),
        ExecuteMsg::UpdateParams { params } => {
            authorize(&info, &AUTHORITY.load(deps.storage)?)?;
            params.validate()?;
            PARAMS.save(deps.storage, &params)?;
            Ok(Response::new())
        }
        ExecuteMsg::AfterValidatorBonded { consensus_address } => {
            authorize(&info, &staking::address(deps.as_ref())?)?;
            liveness::after_validator_bonded(
                deps,
                env,
                &cons_address(&consensus_address)?,
            )
        }
    }
}

fn reject_funds(info: &MessageInfo) -> Result<(), ContractError> {
    if info.funds.is_empty() {
        Ok(())
    } else {
        Err(ContractError::Funds)
    }
}

fn authorize(info: &MessageInfo, allowed: &str) -> Result<(), ContractError> {
    if info.sender.as_str() == allowed {
        Ok(())
    } else {
        Err(ContractError::Unauthorized(info.sender.to_string()))
    }
}

/// The checks run in the order of the Go keeper, so the same request fails
/// with the same error.
fn unjail(
    deps: DepsMut<HostQuery>,
    env: Env,
    info: MessageInfo,
) -> Result<Response, ContractError> {
    let staking = staking::address(deps.as_ref())?;
    let validator: Option<UnjailInfo> = deps.querier.query_wasm_smart(
        &staking,
        &StakingQuery::UnjailInfo {
            operator: info.sender.into_string(),
        },
    )?;
    let validator = validator.ok_or(ContractError::NoValidatorForAddress)?;
    let tokens = validator
        .self_delegation
        .ok_or(ContractError::MissingSelfDelegation)?;
    if tokens < validator.min_self_delegation {
        return Err(ContractError::SelfDelegationTooLow {
            tokens: tokens.to_string(),
            minimum: validator.min_self_delegation.to_string(),
        });
    }
    if !validator.jailed {
        return Err(ContractError::ValidatorNotJailed);
    }
    // A validator that never bonded has no signing info and can leave jail
    // once its self-delegation is high enough.
    let address = cons_address(&validator.consensus_address)?;
    if let Some(signing) = INFO.may_load(deps.storage, &address)? {
        let now = i128::from(env.block.time.nanos());
        if signing.tombstoned || now < signing.jailed_until_ns.i128() {
            return Err(ContractError::ValidatorJailed);
        }
    }
    Ok(Response::new().add_message(staking::execute(
        staking,
        &StakingExecute::Unjail {
            consensus_address: validator.consensus_address,
        },
    )?))
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn query(
    deps: Deps<HostQuery>,
    env: Env,
    msg: QueryMsg,
) -> Result<Binary, ContractError> {
    let limit = |limit: Option<u32>| {
        limit.unwrap_or(DEFAULT_LIMIT).min(MAX_LIMIT) as usize
    };
    Ok(match msg {
        QueryMsg::Params {} => to_json_binary(&PARAMS.load(deps.storage)?)?,
        QueryMsg::SigningInfo { address } => {
            let raw = parse_bech32(&address)?;
            let info = INFO
                .may_load(deps.storage, &raw)?
                .ok_or(ContractError::NoSigningInfoFound)?;
            let running = Running::load(deps.storage)?;
            to_json_binary(&SigningInfoResponse {
                address,
                info: liveness::current_info(
                    &running,
                    env.block.height,
                    &raw,
                    info,
                ),
            })?
        }
        QueryMsg::SigningInfos {
            start_after,
            limit: max,
        } => {
            let after = start_after.as_deref().map(parse_bech32).transpose()?;
            let running = Running::load(deps.storage)?;
            let min = after.as_ref().map(|a| Bound::exclusive(a.as_slice()));
            let infos = INFO
                .range(deps.storage, min, None, Order::Ascending)
                .take(limit(max))
                .map(|record| {
                    let (address, info) = record?;
                    let address = cons_address(&address)?;
                    Ok(SigningInfoResponse {
                        address: bech32_address(&address),
                        info: liveness::current_info(
                            &running,
                            env.block.height,
                            &address,
                            info,
                        ),
                    })
                })
                .collect::<Result<Vec<_>, ContractError>>()?;
            to_json_binary(&infos)?
        }
        QueryMsg::MissedSlots { address } => {
            let slots = missed_slots(deps.storage, &parse_bech32(&address)?)?;
            let slots: Vec<Int64> = slots.into_iter().map(Int64::new).collect();
            to_json_binary(&slots)?
        }
        QueryMsg::Evidence { hash } => {
            to_json_binary(&EVIDENCE.may_load(deps.storage, &hash)?)?
        }
        QueryMsg::AllEvidence {
            start_after,
            limit: max,
        } => {
            let min = start_after.as_ref().map(|h| Bound::exclusive(&**h));
            let items = EVIDENCE
                .range(deps.storage, min, None, Order::Ascending)
                .take(limit(max))
                .map(|record| {
                    let (hash, evidence) = record?;
                    Ok(EvidenceResponse {
                        hash: hash.into(),
                        evidence,
                    })
                })
                .collect::<StdResult<Vec<_>>>()?;
            to_json_binary(&items)?
        }
    })
}
