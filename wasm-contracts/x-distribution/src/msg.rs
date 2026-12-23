use nibiru_std::cw::{CosmosMsg, CustomMsg, CustomQuery};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};

use nibiru_std::legacy_dec::LegacyDec as Dec;
use x_staking::msg::Hook;
use x_staking::types::{AccAddr, ConsAddr, ValAddr};

use crate::coins::{Coin, DecCoins};
use crate::state::{Config, Params, ValidatorRewards};

/// Carries nothing. The upgrade that installs the contract writes its records,
/// and without them every call fails.
#[cw_serde]
pub struct InstantiateMsg {}

#[cw_serde]
pub enum ExecuteMsg {
    /// The sender is the delegator.
    SetWithdrawAddress { withdraw_address: AccAddr },
    /// The sender is the delegator. Response data: `Vec<Coin>`.
    WithdrawDelegatorReward { validator: ValAddr },
    /// The sender is the validator's operator account. Response data:
    /// `Vec<Coin>`.
    WithdrawValidatorCommission {},
    /// Moves the sender's coins into the pool.
    FundCommunityPool { amount: Vec<Coin> },
    /// Authority only.
    UpdateParams { params: Params },
    /// Authority only.
    CommunityPoolSpend {
        recipient: AccAddr,
        amount: Vec<Coin>,
    },
}

/// Called by the host only.
#[cw_serde]
pub enum SudoMsg {
    /// The host first moves all of the fee collector's coins to the
    /// distribution account, and passes them as `fees`.
    BeginBlock { fees: Vec<Coin>, votes: Vec<Vote> },
    /// All hooks of one staking call, in the order the Go keeper makes them.
    /// They succeed or fail together. Rewards that a
    /// hook pays must reach the delegator before staking takes its coins.
    Hooks { hooks: Vec<Hook> },
    /// Records coins that a native module already moved to the
    /// distribution account for the pool.
    CommunityPoolFunded { amount: Vec<Coin> },
}

#[cw_serde]
pub struct Vote {
    pub validator: ConsAddr,
    pub power: u64,
}

#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(Config)]
    Config {},
    #[returns(Params)]
    Params {},
    #[returns(DecCoins)]
    CommunityPool {},
    /// Period, current rewards, commission and outstanding rewards. Zero
    /// values if the validator has no record.
    #[returns(ValidatorRewards)]
    ValidatorRewards { validator: ValAddr },
    #[returns(AccAddr)]
    WithdrawAddress { delegator: AccAddr },
    #[returns(DecCoins)]
    DelegationRewards {
        delegator: AccAddr,
        validator: ValAddr,
    },
    #[returns(DelegationTotalRewardsResponse)]
    DelegationTotalRewards { delegator: AccAddr },
    /// Slashes in height order, at most 100 per page.
    #[returns(Vec<Slash>)]
    ValidatorSlashes {
        validator: ValAddr,
        start_after: Option<(u64, u64)>,
        limit: Option<u32>,
    },
    /// All outstanding rewards plus the community pool. Its whole part must
    /// equal the distribution account's balance.
    #[returns(DecCoins)]
    Holdings {},
}

#[cw_serde]
pub struct DelegationTotalRewardsResponse {
    pub rewards: Vec<DelegationReward>,
    pub total: DecCoins,
}

#[cw_serde]
pub struct DelegationReward {
    pub validator: ValAddr,
    pub reward: DecCoins,
}

#[cw_serde]
pub struct Slash {
    pub height: u64,
    pub period: u64,
    pub fraction: Dec,
}

/// Bank operations granted to this contract's role by the host.
#[cw_serde]
pub enum HostMsg {
    SendFromModule {
        to: AccAddr,
        amount: Vec<Coin>,
    },
    SendFromCaller {
        from: AccAddr,
        to: AccAddr,
        amount: Vec<Coin>,
    },
}
impl CustomMsg for HostMsg {}

impl From<HostMsg> for CosmosMsg<HostMsg> {
    fn from(msg: HostMsg) -> Self {
        Self::Custom(msg)
    }
}

#[cw_serde]
pub enum HostQuery {
    /// Address of the contract registered for a role, or null.
    XContract { role: String },
    /// Whether bank refuses to send coins to this address.
    BlockedAddr { address: AccAddr },
}
impl CustomQuery for HostQuery {}
