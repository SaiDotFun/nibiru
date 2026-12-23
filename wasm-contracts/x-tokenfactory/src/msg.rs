use nibiru_std::cw::{CosmosMsg, CustomMsg, Uint256, Uint64};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};

#[cw_serde]
pub struct Params {
    pub denom_creation_gas_consume: Uint64,
}

/// A registered denom "tf/{creator}/{subdenom}". An empty admin means that
/// nobody can mint, burn, or edit it.
#[cw_serde]
pub struct DenomRecord {
    pub denom: String,
    pub admin: String,
}

/// The host imports the parameters and denoms as raw records right after
/// instantiation, so they are not part of this message.
#[cw_serde]
pub struct InstantiateMsg {
    /// Account that may update the parameters: the gov module account.
    pub authority: String,
}

/// Bank metadata as the SDK's JSON encodes it, which omits empty fields.
#[cw_serde]
#[derive(Default)]
#[serde(default)]
pub struct Metadata {
    pub description: String,
    pub denom_units: Vec<DenomUnit>,
    pub base: String,
    pub display: String,
    pub name: String,
    pub symbol: String,
    pub uri: String,
    pub uri_hash: String,
}

#[cw_serde]
#[derive(Default)]
#[serde(default)]
pub struct DenomUnit {
    pub denom: String,
    pub exponent: u32,
    pub aliases: Vec<String>,
}

#[cw_serde]
pub enum ExecuteMsg {
    CreateDenom {
        subdenom: String,
    },
    ChangeAdmin {
        denom: String,
        new_admin: String,
    },
    UpdateParams {
        params: Params,
    },
    /// Mints to `mint_to`, or to the sender when it is omitted.
    Mint {
        denom: String,
        amount: Uint256,
        mint_to: Option<String>,
    },
    /// Burns from `burn_from`, or from the sender when it is omitted.
    Burn {
        denom: String,
        amount: Uint256,
        burn_from: Option<String>,
    },
    /// Burns the sender's own coins of any denom.
    BurnNative {
        denom: String,
        amount: Uint256,
    },
    SetDenomMetadata {
        metadata: Metadata,
    },
    /// Sets the metadata of any bank denom. Requires sudo root or `tf_oper`.
    SudoSetDenomMetadata {
        metadata: Metadata,
    },
}

#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(Params)]
    Params {},
    #[returns(Vec<String>)]
    Denoms { creator: String },
    #[returns(DenomRecord)]
    Denom { denom: String },
}

/// Bank operations the host grants to the registered instance.
#[cw_serde]
pub enum HostMsg {
    Mint {
        denom: String,
        amount: Uint256,
        to: String,
    },
    Burn {
        denom: String,
        amount: Uint256,
        from: String,
    },
    SetDenomMetadata {
        metadata: Metadata,
    },
}

impl CustomMsg for HostMsg {}

impl From<HostMsg> for CosmosMsg<HostMsg> {
    fn from(msg: HostMsg) -> Self {
        Self::Custom(msg)
    }
}
