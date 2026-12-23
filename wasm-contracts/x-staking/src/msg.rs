use nibiru_std::cw::{
    Binary, Coin, CustomMsg, CustomQuery, Int64, Timestamp, Uint128,
};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};

use nibiru_std::legacy_dec::LegacyDec;
use crate::types::{
    AccAddr, CommissionRates, ConsAddr, Delegation, Description, Params, Pool,
    ValAddr, Validator,
};

#[cw_serde]
pub struct InstantiateMsg {
    pub params: Params,
}

/// The sender is the delegator, or the operator's own account for the two
/// validator messages. Only the x/slashing contract can slash and unjail.
#[cw_serde]
pub enum ExecuteMsg {
    CreateValidator {
        description: Description,
        commission: CommissionRates,
        min_self_delegation: Uint128,
        /// Raw ed25519 key.
        pubkey: Binary,
        value: Coin,
    },
    EditValidator {
        description: Description,
        commission_rate: Option<LegacyDec>,
        min_self_delegation: Option<Uint128>,
    },
    Delegate {
        validator: ValAddr,
        amount: Coin,
    },
    /// Returns [`CompletionResponse`].
    BeginRedelegate {
        validator_src: ValAddr,
        validator_dst: ValAddr,
        amount: Coin,
    },
    /// Returns [`CompletionResponse`].
    Undelegate {
        validator: ValAddr,
        amount: Coin,
    },
    CancelUnbondingDelegation {
        validator: ValAddr,
        amount: Coin,
        creation_height: i64,
    },
    /// Returns the burned amount as a JSON `Uint128`, zero if the validator is
    /// gone.
    Slash {
        consensus_address: Binary,
        /// Can be negative near genesis.
        infraction_height: Int64,
        power: Int64,
        fraction: LegacyDec,
        /// Jail the validator after the slash.
        jail: bool,
    },
    Unjail {
        consensus_address: Binary,
    },
}

#[cw_serde]
pub struct CompletionResponse {
    /// `None` when a redelegation from an unbonded validator is already done.
    pub completion_time: Option<Timestamp>,
}

pub const SLASHING_ROLE: &str = "x/slashing";

/// Answered by the host, which owns the registry of system contracts.
#[cw_serde]
pub enum HostQuery {
    /// Address registered for `role`, or null.
    XContract { role: String },
}

impl CustomQuery for HostQuery {}

/// Calls only the host can make. It checks the gov authority for
/// `update_params`.
#[cw_serde]
pub enum SudoMsg {
    UpdateParams(Params),
    /// Returns the protobuf `cosmos.staking.v1beta1.ValidatorUpdates`.
    EndBlock {},
}

/// The host can also serve every existing gRPC query from the contract's
/// store, because the records are the Go module's own. These are for contracts.
#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(Params)]
    Params {},
    #[returns(Option<Validator>)]
    Validator { operator: ValAddr },
    /// In request order.
    #[returns(Vec<Option<Validator>>)]
    ValidatorsByConsAddr { cons_addrs: Vec<ConsAddr> },
    /// What x/slashing needs for every vote in a block, in request order.
    #[returns(Vec<ConsensusStatus>)]
    ConsensusStatus { addresses: Vec<Binary> },
    #[returns(Option<UnjailInfo>)]
    UnjailInfo { operator: AccAddr },
    /// The stake a gov tally counts.
    #[returns(TallyValidators)]
    TallyValidators {},
    /// Per delegator, in request order.
    #[returns(TallyDelegations)]
    TallyDelegations { delegators: Vec<AccAddr> },
    /// The validator set of the last block, in operator order.
    #[returns(Vec<Validator>)]
    LastValidators {},
    #[returns(Option<Delegation>)]
    Delegation {
        delegator: AccAddr,
        validator: ValAddr,
    },
    /// Up to 100 at a time, in validator order.
    #[returns(Vec<Delegation>)]
    DelegatorDelegations {
        delegator: AccAddr,
        start_after: Option<ValAddr>,
        limit: Option<u32>,
    },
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
pub struct TallyValidators {
    /// Tokens of every bonded validator, which is what the bonded pool holds.
    pub bonded_tokens: Uint128,
    /// Bonded validators in the power index, strongest first.
    pub validators: Vec<TallyValidator>,
}

#[cw_serde]
pub struct TallyValidator {
    pub operator: ValAddr,
    pub tokens: Uint128,
    pub shares: LegacyDec,
}

#[cw_serde]
pub struct TallyDelegations {
    pub delegations: Vec<Vec<(ValAddr, LegacyDec)>>,
}

/// The one message a call emits. The host applies the effects in order, and an
/// error in any of them fails the whole call.
#[cw_serde]
pub struct HostMsg {
    pub staking: Vec<Effect>,
}

impl CustomMsg for HostMsg {}

#[cw_serde]
pub enum Effect {
    /// `DelegateCoinsFromAccountToModule`, which also tracks vesting.
    DelegateCoins {
        delegator: AccAddr,
        pool: Pool,
        amount: Coin,
    },
    /// `UndelegateCoinsFromModuleToAccount`, always from the not-bonded pool.
    UndelegateCoins { delegator: AccAddr, amount: Coin },
    /// Moves coins into `to` from the other pool.
    MovePool { to: Pool, amount: Coin },
    Burn { pool: Pool, amount: Coin },
    Hook(Hook),
    /// A native event, without the `wasm-` prefix.
    Event {
        #[serde(rename = "type")]
        kind: String,
        attributes: Vec<(String, String)>,
    },
}

/// Calls to distribution and slashing. Each carries the staking values from
/// the moment the Go module would have called it. Use those values and do not
/// query staking: by the time a hook runs, staking has finished its own writes.
#[cw_serde]
pub enum Hook {
    AfterValidatorCreated {
        validator: ValAddr,
        /// Raw ed25519 key.
        consensus_pubkey: Binary,
    },
    AfterValidatorRemoved {
        validator: ValAddr,
        cons_addr: ConsAddr,
    },
    AfterValidatorBonded {
        validator: ValAddr,
        cons_addr: ConsAddr,
    },
    /// Distribution ends the validator's period.
    BeforeDelegationCreated {
        delegator: AccAddr,
        validator: ValidatorStake,
    },
    /// Distribution withdraws the delegator's rewards.
    BeforeDelegationSharesModified {
        delegator: AccAddr,
        validator: ValidatorStake,
        shares: LegacyDec,
    },
    /// Distribution starts tracking the new stake.
    AfterDelegationModified {
        delegator: AccAddr,
        validator: ValidatorStake,
        shares: LegacyDec,
    },
    BeforeValidatorSlashed {
        validator: ValidatorStake,
        fraction: LegacyDec,
    },
}

#[cw_serde]
pub struct ValidatorStake {
    pub operator: ValAddr,
    pub tokens: Uint128,
    pub delegator_shares: LegacyDec,
}

impl From<&Validator> for ValidatorStake {
    fn from(validator: &Validator) -> Self {
        Self {
            operator: validator.operator.clone(),
            tokens: validator.tokens,
            delegator_shares: validator.delegator_shares,
        }
    }
}
