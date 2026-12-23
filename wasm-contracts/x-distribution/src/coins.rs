//! Coin sets with the ordering and rounding of the Go SDK's `Coins` and
//! `DecCoins`.
use std::cmp::Ordering;
use std::fmt;

use nibiru_std::cw::{StdError, StdResult, Uint256};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::legacy_dec::LegacyDec as Dec;

/// A bank coin. SDK amounts have 256 bits, which `cw::Coin` cannot hold.
#[cw_serde]
#[derive(Eq)]
pub struct Coin {
    pub denom: String,
    pub amount: Uint256,
}

pub fn coins_to_string(coins: &[Coin]) -> String {
    coins
        .iter()
        .map(|coin| format!("{}{}", coin.amount, coin.denom))
        .collect::<Vec<_>>()
        .join(",")
}

#[cw_serde]
#[derive(Eq)]
pub struct DecCoin {
    pub denom: String,
    pub amount: Dec,
}

/// Decimal coins sorted by denom, without zero amounts.
#[cw_serde]
#[derive(Default, Eq)]
pub struct DecCoins(pub Vec<DecCoin>);

/// Go `TruncateInt`, for the 256 bits that `LegacyDec::truncate_int` lacks.
fn whole_part(amount: Dec) -> StdResult<Uint256> {
    let text = amount.to_string();
    text.split('.')
        .next()
        .unwrap_or_default()
        .parse()
        .map_err(|_| StdError::generic_err("decimal is not a coin amount"))
}

impl DecCoins {
    /// Requires sorted, unique and positive coins, as `sdk.Coins.Validate`.
    pub fn from_coins(coins: &[Coin]) -> StdResult<Self> {
        let sorted = coins.windows(2).all(|w| w[0].denom < w[1].denom);
        if !sorted
            || coins
                .iter()
                .any(|c| c.amount.is_zero() || c.denom.is_empty())
        {
            return Err(StdError::generic_err("invalid coins"));
        }
        coins
            .iter()
            .map(|coin| {
                Ok(DecCoin {
                    denom: coin.denom.clone(),
                    amount: coin.amount.to_string().parse()?,
                })
            })
            .collect::<StdResult<_>>()
            .map(Self)
    }

    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }

    fn amount_of(&self, denom: &str) -> Dec {
        self.0
            .iter()
            .find(|coin| coin.denom == denom)
            .map_or(Dec::ZERO, |coin| coin.amount)
    }

    fn merge(
        &self,
        other: &Self,
        op: fn(Dec, Dec) -> StdResult<Dec>,
    ) -> StdResult<Self> {
        let (mut a, mut b) =
            (self.0.iter().peekable(), other.0.iter().peekable());
        let mut merged = Vec::with_capacity(self.0.len().max(other.0.len()));
        loop {
            let order = match (a.peek(), b.peek()) {
                (None, None) => return Ok(Self(merged)),
                (Some(_), None) => Ordering::Less,
                (None, Some(_)) => Ordering::Greater,
                (Some(a), Some(b)) => a.denom.cmp(&b.denom),
            };
            let left = if order.is_le() { a.next() } else { None };
            let right = if order.is_ge() { b.next() } else { None };
            let Some(coin) = left.or(right) else { continue };
            let amount = op(
                left.map_or(Dec::ZERO, |c| c.amount),
                right.map_or(Dec::ZERO, |c| c.amount),
            )?;
            if !amount.is_zero() {
                merged.push(DecCoin {
                    denom: coin.denom.clone(),
                    amount,
                });
            }
        }
    }

    pub fn add(&self, other: &Self) -> StdResult<Self> {
        self.merge(other, Dec::add)
    }

    /// Fails if any resulting amount is negative.
    pub fn sub(&self, other: &Self) -> StdResult<Self> {
        let result = self.merge(other, Dec::sub)?;
        if result.0.iter().any(|coin| coin.amount.is_negative()) {
            return Err(StdError::generic_err("negative coin amount"));
        }
        Ok(result)
    }

    /// Applies one operation to every amount and drops zero results.
    pub fn map(&self, op: impl Fn(Dec) -> StdResult<Dec>) -> StdResult<Self> {
        let mut result = Vec::with_capacity(self.0.len());
        for coin in &self.0 {
            let amount = op(coin.amount)?;
            if !amount.is_zero() {
                result.push(DecCoin {
                    denom: coin.denom.clone(),
                    amount,
                });
            }
        }
        Ok(Self(result))
    }

    /// The smaller amount of each denom.
    pub fn intersect(&self, other: &Self) -> Self {
        let mut result = self.clone();
        for coin in &mut result.0 {
            coin.amount = coin.amount.min(other.amount_of(&coin.denom));
        }
        result.0.retain(|coin| !coin.amount.is_zero());
        result
    }

    /// Splits whole coins from the fractions that stay in the module.
    pub fn truncate(&self) -> StdResult<(Vec<Coin>, Self)> {
        let mut whole = Vec::new();
        for coin in &self.0 {
            let amount = whole_part(coin.amount)?;
            if !amount.is_zero() {
                whole.push(Coin {
                    denom: coin.denom.clone(),
                    amount,
                });
            }
        }
        let change = self.sub(&Self::from_coins(&whole)?)?;
        Ok((whole, change))
    }
}

impl fmt::Display for DecCoins {
    fn fmt(&self, f: &mut fmt::Formatter) -> fmt::Result {
        for (i, coin) in self.0.iter().enumerate() {
            let comma = if i == 0 { "" } else { "," };
            write!(f, "{comma}{}{}", coin.amount, coin.denom)?;
        }
        Ok(())
    }
}
