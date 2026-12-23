//! The interface this contract needs from the x/staking contract.

use nibiru_std::cw::{
    to_json_binary, Binary, CustomQuery, Decimal, Deps, Int64, QueryRequest,
    StdResult, Uint128, WasmMsg,
};
use nibiru_std::cw_schema::cw_serde;

pub const STAKING_ROLE: &str = "x/staking";

/// Answered by the host, which owns the registry of system contracts.
#[cw_serde]
pub enum HostQuery {
    /// Address of the instance registered for `role`, as a JSON string.
    XContract { role: String },
}
impl CustomQuery for HostQuery {}

#[cw_serde]
pub enum StakingQuery {
    /// Returns `Vec<ConsensusStatus>` in the order of `addresses`.
    ConsensusStatus { addresses: Vec<Binary> },
    /// Returns `Option<UnjailInfo>`. `operator` is an account address.
    UnjailInfo { operator: String },
}

#[cw_serde]
#[derive(Default)]
pub struct ConsensusStatus {
    pub found: bool,
    pub jailed: bool,
    pub unbonded: bool,
}

#[cw_serde]
pub struct UnjailInfo {
    pub consensus_address: Binary,
    pub jailed: bool,
    pub min_self_delegation: Uint128,
    /// Tokens behind the operator's own delegation, truncated.
    pub self_delegation: Option<Uint128>,
}

#[cw_serde]
pub enum StakingExecute {
    /// Response data is the burned amount as a JSON `Uint128`.
    Slash {
        consensus_address: Binary,
        /// Can be negative near genesis, as in Go.
        infraction_height: Int64,
        power: Int64,
        fraction: Decimal,
        /// Jail the validator after the slash.
        jail: bool,
    },
    Unjail {
        consensus_address: Binary,
    },
}

pub fn address(deps: Deps<HostQuery>) -> StdResult<String> {
    deps.querier
        .query(&QueryRequest::Custom(HostQuery::XContract {
            role: STAKING_ROLE.to_string(),
        }))
}

pub fn statuses(
    deps: Deps<HostQuery>,
    staking: &str,
    addresses: Vec<Binary>,
) -> StdResult<Vec<ConsensusStatus>> {
    if addresses.is_empty() {
        return Ok(vec![]);
    }
    let count = addresses.len();
    let found: Vec<ConsensusStatus> = deps.querier.query_wasm_smart(
        staking,
        &StakingQuery::ConsensusStatus { addresses },
    )?;
    if found.len() != count {
        return Err(nibiru_std::cw::StdError::generic_err(
            "x/staking returned the wrong number of validator statuses",
        ));
    }
    Ok(found)
}

pub fn execute(staking: String, msg: &StakingExecute) -> StdResult<WasmMsg> {
    Ok(WasmMsg::Execute {
        contract_addr: staking,
        msg: to_json_binary(msg)?,
        funds: vec![],
    })
}
