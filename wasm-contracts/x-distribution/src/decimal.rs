//! Fixed-point decimals and coin sets with the rounding of the Go SDK's
//! `LegacyDec` and `DecCoins`.
use std::cmp::Ordering;
use std::fmt;

use bnum::types::I1024;
use nibiru_std::cw::{StdError, StdResult, Uint256};
use nibiru_std::cw_schema::cw_serde;
use schemars::JsonSchema;
use serde::{Deserialize, Serialize};

const PRECISION: u64 = 1_000_000_000_000_000_000;

fn scale() -> I1024 {
    I1024::from(PRECISION)
}

/// A signed decimal with 18 fractional digits, stored as its atomics.
/// JSON uses the Go form, for example `"1.500000000000000000"`.
#[derive(
    Clone,
    Copy,
    Debug,
    PartialEq,
    Eq,
    PartialOrd,
    Ord,
    Serialize,
    Deserialize,
    JsonSchema,
)]
#[serde(try_from = "String", into = "String")]
pub struct Dec(#[schemars(with = "String")] I1024);

impl Dec {
    pub const ZERO: Self = Self(I1024::ZERO);

    pub fn one() -> Self {
        Self(scale())
    }

    pub fn atomics(value: u64) -> Self {
        Self(I1024::from(value))
    }

    pub fn is_zero(&self) -> bool {
        self.0 == I1024::ZERO
    }

    pub fn is_negative(&self) -> bool {
        self.0 < I1024::ZERO
    }

    // Go accepts magnitudes up to 2^256 * 10^18. Products of two such values
    // and the extra 10^36 factor in `quo` stay far below 1023 bits.
    fn checked(value: I1024) -> StdResult<Self> {
        let limit = (I1024::ONE << 256u32) * scale();
        if value > limit || value < -limit {
            return Err(StdError::generic_err("decimal overflow"));
        }
        Ok(Self(value))
    }

    pub fn add(self, other: Self) -> StdResult<Self> {
        Self::checked(self.0 + other.0)
    }

    pub fn sub(self, other: Self) -> StdResult<Self> {
        Self::checked(self.0 - other.0)
    }

    /// Rounds half to even.
    pub fn mul(self, other: Self) -> StdResult<Self> {
        Self::round(self.0 * other.0)
    }

    pub fn mul_truncate(self, other: Self) -> StdResult<Self> {
        Self::checked(self.0 * other.0 / scale())
    }

    pub fn mul_int(self, value: Uint256) -> StdResult<Self> {
        Self::checked(self.0 * integer(value)?)
    }

    /// Truncates at 36 digits, then rounds half to even, as Go does.
    pub fn quo(self, other: Self) -> StdResult<Self> {
        other.nonzero()?;
        Self::round(self.0 * scale() * scale() / other.0)
    }

    pub fn quo_truncate(self, other: Self) -> StdResult<Self> {
        other.nonzero()?;
        Self::checked(self.0 * scale() / other.0)
    }

    fn nonzero(self) -> StdResult<()> {
        if self.is_zero() {
            return Err(StdError::generic_err("decimal division by zero"));
        }
        Ok(())
    }

    fn round(value: I1024) -> StdResult<Self> {
        let (quotient, remainder) =
            (value.abs() / scale(), value.abs() % scale());
        let half = I1024::from(PRECISION / 2);
        let odd = quotient % I1024::from(2u8) != I1024::ZERO;
        let up = remainder > half || (remainder == half && odd);
        let result = if up { quotient + I1024::ONE } else { quotient };
        Self::checked(if value < I1024::ZERO { -result } else { result })
    }

    /// Drops the fraction. Negative and oversized values are errors.
    pub fn truncate_int(self) -> StdResult<Uint256> {
        (self.0 / scale())
            .to_string()
            .parse()
            .map_err(|_| StdError::generic_err("decimal is not a coin amount"))
    }
}

fn integer(value: Uint256) -> StdResult<I1024> {
    I1024::from_be_slice(&value.to_be_bytes())
        .ok_or_else(|| StdError::generic_err("integer overflow"))
}

impl TryFrom<Uint256> for Dec {
    type Error = StdError;

    fn try_from(value: Uint256) -> StdResult<Self> {
        Self::checked(integer(value)? * scale())
    }
}

impl fmt::Display for Dec {
    fn fmt(&self, f: &mut fmt::Formatter) -> fmt::Result {
        let sign = if self.is_negative() { "-" } else { "" };
        let abs = self.0.abs();
        let whole = abs / scale();
        // The remainder is below 10^18, so it always fits.
        let fraction = u64::try_from(abs % scale()).map_err(|_| fmt::Error)?;
        write!(f, "{sign}{whole}.{fraction:018}")
    }
}

impl From<Dec> for String {
    fn from(value: Dec) -> Self {
        value.to_string()
    }
}

impl std::str::FromStr for Dec {
    type Err = StdError;

    fn from_str(text: &str) -> StdResult<Self> {
        let invalid = || StdError::generic_err("invalid decimal");
        let unsigned = text.strip_prefix('-').unwrap_or(text);
        let (whole, fraction) = match unsigned.split_once('.') {
            Some((_, "")) => return Err(invalid()),
            Some(parts) => parts,
            None => (unsigned, ""),
        };
        let mut digits = whole.bytes().chain(fraction.bytes());
        // 2^256 has 78 digits, which also bounds the parsing work.
        if whole.is_empty()
            || whole.len() > 78
            || fraction.len() > 18
            || !digits.all(|b| b.is_ascii_digit())
        {
            return Err(invalid());
        }
        let value: I1024 = format!("{whole}{fraction:0<18}")
            .parse()
            .map_err(|_| invalid())?;
        Self::checked(if text.starts_with('-') { -value } else { value })
    }
}

impl TryFrom<String> for Dec {
    type Error = StdError;

    fn try_from(text: String) -> StdResult<Self> {
        text.parse()
    }
}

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
                    amount: coin.amount.try_into()?,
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
            let amount = coin.amount.truncate_int()?;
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
