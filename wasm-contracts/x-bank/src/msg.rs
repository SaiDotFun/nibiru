use nibiru_std::cw::{DenomMetadata, Uint256};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};

use crate::state::{Minter, Policy};

/// Like `cosmwasm_std::Coin`, with the full 256-bit range of an SDK amount.
#[cw_serde]
pub struct Coin {
    pub denom: String,
    pub amount: Uint256,
}

// Every list of coins must be valid SDK coins: positive amounts, in strictly
// ascending order of denom.

#[cw_serde]
pub struct InstantiateMsg {
    pub policy: Policy,
    pub minters: Vec<NamedMinter>,
    /// Starting balances. Leave empty when an upgrade imports the records.
    #[serde(default)]
    pub genesis: Genesis,
}

#[cw_serde]
pub struct NamedMinter {
    pub name: String,
    pub minter: Minter,
}

#[cw_serde]
#[derive(Default)]
pub struct Genesis {
    pub balances: Vec<Balance>,
    /// The sum of balances if empty. Otherwise it must equal that sum, except
    /// for `unibi`, where `net_wei` records the difference.
    pub supply: Vec<Coin>,
    pub metadata: Vec<DenomMetadata>,
    pub wei: Vec<WeiRemainder>,
}

#[cw_serde]
pub struct Balance {
    pub address: String,
    pub coins: Vec<Coin>,
}

#[cw_serde]
pub struct WeiRemainder {
    pub address: String,
    /// Less than 10^12.
    pub wei: Uint256,
}

#[cw_serde]
pub struct MigrateMsg {}

/// Host-only operations. The host has already checked signatures.
#[cw_serde]
pub enum SudoMsg {
    /// A signed `MsgSend`, or `BankMsg::Send` from a contract.
    Send {
        from: String,
        to: String,
        amount: Vec<Coin>,
    },
    /// A signed `MsgMultiSend`. `from` pays the sum of the outputs.
    MultiSend {
        from: String,
        outputs: Vec<Output>,
    },
    /// Funds attached to a contract call. Has the rules of `Send`, without
    /// its `message` event. Does nothing if `amount` is empty.
    AttachFunds {
        from: String,
        contract: String,
        amount: Vec<Coin>,
    },
    /// Withholds a transaction fee into the fee collector. Does nothing if
    /// `amount` is empty.
    PayFee {
        payer: String,
        amount: Vec<Coin>,
    },
    /// Protocol transfer without send restrictions, into a module account.
    Transfer {
        from: String,
        to: String,
        amount: Vec<Coin>,
    },
    /// Protocol payment out of a module account. The recipient must not be
    /// blocked.
    PayOut {
        from: String,
        to: String,
        amount: Vec<Coin>,
    },
    /// Moves a delegation into a staking pool.
    Delegate {
        delegator: String,
        pool: String,
        amount: Vec<Coin>,
    },
    Undelegate {
        pool: String,
        delegator: String,
        amount: Vec<Coin>,
    },
    /// Mints as the named minter, then pays out to `to` if given.
    Mint {
        minter: String,
        amount: Vec<Coin>,
        to: Option<String>,
    },
    /// Burns as the named minter, first collecting the coins from `from` if
    /// given. The host decides whether `from` may be charged.
    Burn {
        minter: String,
        amount: Vec<Coin>,
        from: Option<String>,
    },
    /// Changes 18-decimal NIBI balances, in order. Used by the EVM.
    ChangeWei { changes: Vec<WeiChange> },
    SetMetadata { metadata: DenomMetadata },
    /// Adds, replaces or removes a named minter.
    SetMinter {
        name: String,
        minter: Option<Minter>,
    },
    SetBlocked { address: String, blocked: bool },
}

#[cw_serde]
pub struct Output {
    pub to: String,
    pub amount: Vec<Coin>,
}

#[cw_serde]
pub enum WeiChange {
    Add { address: String, wei: Uint256 },
    Sub { address: String, wei: Uint256 },
}

/// Operations open to other contracts. Ordinary accounts spend through the
/// host, which turns `MsgSend` and `BankMsg` into [`SudoMsg`].
#[cw_serde]
pub enum ExecuteMsg {
    /// Named minters only: mints, then pays out to `to` if given.
    Mint {
        minter: String,
        amount: Vec<Coin>,
        to: Option<String>,
    },
    /// Named minters only: burns the minter's own coins.
    Burn { minter: String, amount: Vec<Coin> },
    /// Named minters only, for denoms they may mint.
    SetMetadata {
        minter: String,
        metadata: DenomMetadata,
    },
    /// Authority only: `MsgUpdateParams`.
    SetDefaultSendEnabled { enabled: bool },
    /// Authority only: `MsgSetSendEnabled`.
    SetSendEnabled {
        send_enabled: Vec<SendEnabled>,
        use_default_for: Vec<String>,
    },
}

#[cw_serde]
pub struct SendEnabled {
    pub denom: String,
    pub enabled: bool,
}

/// Lists are ordered by the raw store key, return 100 entries by default,
/// and continue after `start_after`.
#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(Coin)]
    Balance { address: String, denom: String },
    #[returns(Vec<Coin>)]
    Balances {
        address: String,
        start_after: Option<String>,
        limit: Option<u32>,
    },
    /// All of an account's NIBI, in wei.
    #[returns(Uint256)]
    WeiBalance { address: String },
    /// The amounts below one unibi.
    #[returns(Vec<WeiRemainder>)]
    WeiRemainders {
        start_after: Option<String>,
        limit: Option<u32>,
    },
    /// Wei added minus wei removed by `ChangeWei`, over all blocks. The
    /// change within one block is the difference between two answers.
    #[returns(nibiru_std::cw::Int256)]
    NetWei {},
    #[returns(Coin)]
    Supply { denom: String },
    #[returns(Vec<Coin>)]
    TotalSupply {
        start_after: Option<String>,
        limit: Option<u32>,
    },
    #[returns(Option<DenomMetadata>)]
    Metadata { denom: String },
    #[returns(Vec<DenomMetadata>)]
    AllMetadata {
        start_after: Option<String>,
        limit: Option<u32>,
    },
    #[returns(Vec<Holder>)]
    Holders {
        denom: String,
        start_after: Option<String>,
        limit: Option<u32>,
    },
    #[returns(Policy)]
    Policy {},
    #[returns(Option<Minter>)]
    Minter { name: String },
}

#[cw_serde]
pub struct Holder {
    pub address: String,
    pub balance: Coin,
}
