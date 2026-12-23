//! Storage layout. The state import writes these records directly, so a
//! change here is a change to the import format.
//!
//! Validators and delegators are raw address bytes. Values are JSON.
use nibiru_std::cw::{StdResult, Storage};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::{Item, Map};

use nibiru_std::legacy_dec::LegacyDec as Dec;
use x_staking::types::AccAddr;

use crate::coins::DecCoins;

pub const CONFIG: Item<Config> = Item::new("config");
pub const PARAMS: Item<Params> = Item::new("params");
/// Go `FeePool.CommunityPool`.
pub const COMMUNITY_POOL: Item<DecCoins> = Item::new("pool");
/// Withdraw address (bech32) by delegator. Absent means the delegator itself.
pub const WITHDRAW_ADDRS: Map<&[u8], AccAddr> = Map::new("w");
pub const VALIDATORS: Map<&[u8], ValidatorRewards> = Map::new("v");
/// Key: validator, period.
pub const HISTORICAL: Map<(&[u8], u64), HistoricalRewards> = Map::new("h");
/// Key: validator, delegator.
pub const STARTING_INFOS: Map<(&[u8], &[u8]), StartingInfo> = Map::new("d");
/// Slash fraction. Key: validator, height, period the slash ended.
pub const SLASHES: Map<(&[u8], u64, u64), Dec> = Map::new("s");

#[cw_serde]
pub struct Config {
    /// May change params and spend from the community pool (gov module).
    pub authority: AccAddr,
    /// The distribution module account, which holds every coin.
    pub module_account: AccAddr,
    /// Names the zero coin reported when a withdrawal pays nothing.
    pub base_denom: String,
}

#[cw_serde]
pub struct Params {
    pub community_tax: Dec,
    pub withdraw_addr_enabled: bool,
}

/// Go keeps these in three records. Every block touches all three for each
/// validator, so one record saves two reads and two writes per validator.
#[cw_serde]
#[derive(Default)]
pub struct ValidatorRewards {
    /// Go `ValidatorCurrentRewards.Period`: the period now accumulating.
    pub period: u64,
    /// Go `ValidatorCurrentRewards.Rewards`.
    pub current: DecCoins,
    /// Go `ValidatorAccumulatedCommission`.
    pub commission: DecCoins,
    /// Go `ValidatorOutstandingRewards`.
    pub outstanding: DecCoins,
}

#[cw_serde]
pub struct HistoricalRewards {
    /// Rewards per token accumulated from period zero through this period.
    pub ratio: DecCoins,
    /// Delegations, slashes and the current period that still need it.
    pub references: u32,
}

#[cw_serde]
pub struct StartingInfo {
    pub previous_period: u64,
    pub stake: Dec,
    pub height: u64,
}

pub fn add_to_pool(
    storage: &mut dyn Storage,
    amount: &DecCoins,
) -> StdResult<()> {
    if amount.is_empty() {
        return Ok(());
    }
    let pool = COMMUNITY_POOL.load(storage)?.add(amount)?;
    COMMUNITY_POOL.save(storage, &pool)
}
