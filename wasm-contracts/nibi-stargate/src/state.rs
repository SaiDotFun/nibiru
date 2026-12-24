use nibiru_std::cw::Uint256;
use nibiru_std::cw_state::Map;

pub const TOKEN_SUPPLY: Map<&str, Uint256> = Map::new("token_supply");
