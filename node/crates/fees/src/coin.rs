use nibiru_std::proto::cosmos::base::v1beta1::Coin as ProtoCoin;
use ruint::aliases::U256;

use crate::{Error, Result};

/// NIBI's bank denomination: 10^-6 NIBI.
pub const DENOM_UNIBI: &str = "unibi";

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Coin {
    pub denom: String,
    pub amount: U256,
}

impl Coin {
    pub fn new(denom: impl Into<String>, amount: impl Into<U256>) -> Self {
        Coin { denom: denom.into(), amount: amount.into() }
    }
}

impl std::fmt::Display for Coin {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}{}", self.amount, self.denom)
    }
}

/// `sdk.Coins.String`: comma separated, empty for no coins.
pub fn coins_to_string(coins: &[Coin]) -> String {
    coins.iter().map(Coin::to_string).collect::<Vec<_>>().join(",")
}

/// `sdk.ValidateDenom`: `[a-zA-Z][a-zA-Z0-9/:._-]{2,127}`.
pub fn validate_denom(denom: &str) -> std::result::Result<(), String> {
    let b = denom.as_bytes();
    let ok = (3..=128).contains(&b.len())
        && b[0].is_ascii_alphabetic()
        && b.iter().all(|c| c.is_ascii_alphanumeric() || b"/:._-".contains(c));
    if ok { Ok(()) } else { Err(format!("invalid denom: {denom}")) }
}

/// `sdk.Coins.Validate`: valid denoms in strictly ascending order and positive
/// amounts. No coins is valid.
pub fn validate_coins(coins: &[Coin]) -> std::result::Result<(), String> {
    for (i, coin) in coins.iter().enumerate() {
        validate_denom(&coin.denom)?;
        if i > 0 && coin.denom < coins[i - 1].denom {
            return Err(format!("denomination {} is not sorted", coin.denom));
        }
        if i > 0 && coin.denom == coins[i - 1].denom {
            return Err(format!("duplicate denomination {}", coin.denom));
        }
        if coin.amount.is_zero() {
            return Err(format!("coin {} amount is not positive", coin.denom));
        }
    }
    Ok(())
}

/// Parses `math.Int`'s stored form, a decimal string.
pub(crate) fn parse_amount(bytes: &[u8]) -> Result<U256> {
    std::str::from_utf8(bytes)
        .ok()
        .filter(|s| !s.is_empty() && s.bytes().all(|c| c.is_ascii_digit()))
        .and_then(|s| U256::from_str_radix(s, 10).ok())
        .ok_or_else(|| Error::corrupt(format!("amount {bytes:02x?}")))
}

/// The amount of `denom` in coins read from an account record.
pub(crate) fn proto_amount_of(coins: &[ProtoCoin], denom: &str) -> Result<U256> {
    coins
        .iter()
        .find(|c| c.denom == denom)
        .map_or(Ok(U256::ZERO), |c| parse_amount(c.amount.as_bytes()))
}
