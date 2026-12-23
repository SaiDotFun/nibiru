//! Records that the queues and the validator set read and write.

use nibiru_std::cw::{Binary, Decimal256, Timestamp, Uint128};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::Map;

/// Tokens per unit of consensus power.
pub const POWER_REDUCTION: u128 = 1_000_000;

#[cw_serde]
pub struct Params {
    pub unbonding_time_ns: u64,
    pub max_validators: u32,
    pub max_entries: u32,
}

#[cw_serde]
#[derive(Copy)]
pub enum BondStatus {
    Unbonded,
    Unbonding,
    Bonded,
}

#[cw_serde]
pub struct Validator {
    pub consensus_pubkey: Binary,
    pub jailed: bool,
    pub status: BondStatus,
    pub tokens: Uint128,
    pub delegator_shares: Decimal256,
    pub unbonding_height: u64,
    pub unbonding_time: Timestamp,
}

/// Validators by raw operator address.
pub const VALIDATORS: Map<&[u8], Validator> = Map::new("validators");
