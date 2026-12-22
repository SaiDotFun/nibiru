use nibiru_std::cw::Coin;
use nibiru_std::cw_schema::cw_serde;

#[cw_serde]
pub struct InstantiateMsg {}

#[cw_serde]
pub enum ExecuteMsg {
    // For x/tokenfactory
    CreateDenom { subdenom: String },
    Mint { coin: Coin, mint_to: String },
    Burn { coin: Coin, burn_from: String },
    ChangeAdmin { denom: String, new_admin: String },
}

#[derive(nibiru_std::cw_schema::QueryResponses)]
#[cw_serde]
pub enum QueryMsg {}
