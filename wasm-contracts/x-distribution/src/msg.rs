use nibiru_std::cw::{CosmosMsg, CustomMsg, CustomQuery, Uint256};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};

use crate::decimal::{Coin, Dec, DecCoins};
use crate::state::{Config, Params, ValidatorRewards};

/// Validators, delegations and slashes are imported as storage records.
#[cw_serde]
pub struct InstantiateMsg {
    pub config: Config,
    pub params: Params,
    pub community_pool: DecCoins,
}

#[cw_serde]
pub enum ExecuteMsg {
    /// The sender is the delegator.
    SetWithdrawAddress { withdraw_address: String },
    /// The sender is the delegator. Response data: `Vec<Coin>`.
    WithdrawDelegatorReward { validator: String },
    /// The sender is the validator's operator account. Response data:
    /// `Vec<Coin>`.
    WithdrawValidatorCommission {},
    /// Moves the sender's coins into the pool.
    FundCommunityPool { amount: Vec<Coin> },
    /// Authority only.
    UpdateParams { params: Params },
    /// Authority only.
    CommunityPoolSpend {
        recipient: String,
        amount: Vec<Coin>,
    },
    /// Staking contract only. Hooks run in order and succeed or fail
    /// together.
    StakingHooks { hooks: Vec<StakingHook> },
}

/// Staking's hooks. Each carries the staking values at the moment the Go
/// keeper would call the hook, because staking has already written its later
/// state when this message runs.
#[cw_serde]
pub enum StakingHook {
    AfterValidatorCreated {
        validator: String,
    },
    AfterValidatorRemoved {
        validator: String,
    },
    BeforeDelegationCreated {
        validator: String,
        /// Validator tokens before the delegation is added.
        tokens: Uint256,
    },
    /// Pays the delegator's rewards and ends the old delegation record.
    BeforeDelegationSharesModified {
        delegator: String,
        validator: String,
        stake: Stake,
    },
    AfterDelegationModified {
        delegator: String,
        validator: String,
        stake: Stake,
    },
    BeforeValidatorSlashed {
        validator: String,
        /// Validator tokens before the slash.
        tokens: Uint256,
        fraction: Dec,
    },
}

/// One delegation's shares and the validator totals that price them.
#[cw_serde]
pub struct Stake {
    pub shares: Dec,
    pub validator_tokens: Uint256,
    pub validator_shares: Dec,
}

/// Called by the host only.
#[cw_serde]
pub enum SudoMsg {
    /// The host first moves all of the fee collector's coins to the
    /// distribution account, and passes them as `fees`.
    BeginBlock { fees: Vec<Coin>, votes: Vec<Vote> },
    /// Records coins that a native module already moved to the
    /// distribution account for the pool.
    CommunityPoolFunded { amount: Vec<Coin> },
}

#[cw_serde]
pub struct Vote {
    /// Hex consensus address, as in the last commit.
    pub address: String,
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
    ValidatorRewards { validator: String },
    #[returns(String)]
    WithdrawAddress { delegator: String },
    #[returns(DecCoins)]
    DelegationRewards {
        delegator: String,
        validator: String,
    },
    #[returns(DelegationTotalRewardsResponse)]
    DelegationTotalRewards { delegator: String },
    /// Slashes in height order, at most 100 per page.
    #[returns(Vec<Slash>)]
    ValidatorSlashes {
        validator: String,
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
    pub validator: String,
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
        to: String,
        amount: Vec<Coin>,
    },
    SendFromCaller {
        from: String,
        to: String,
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
    BlockedAddr { address: String },
}
impl CustomQuery for HostQuery {}

/// What distribution asks the staking contract. The names match the staking
/// contract's own `QueryMsg`.
#[cw_serde]
pub enum StakingQuery {
    /// `Vec<Option<Commission>>`, in request order.
    CommissionsByConsAddr { addresses: Vec<String> },
    /// `Option<Stake>`. Null if either the validator or delegation is absent.
    DelegationStake {
        delegator: String,
        validator: String,
    },
    /// `Vec<ValidatorStake>` in validator address order.
    DelegatorStakes { delegator: String },
}

#[cw_serde]
pub struct Commission {
    pub validator: String,
    pub rate: Dec,
}

#[cw_serde]
pub struct ValidatorStake {
    pub validator: String,
    pub stake: Stake,
}
