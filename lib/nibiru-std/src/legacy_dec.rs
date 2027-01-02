//! `LegacyDec` from `cosmossdk.io/math`: signed fixed point, 18 decimals, with
//! the same rounding and the same range checks.
use std::{fmt, str::FromStr};

use bnum::types::{I1024, I512};
use bnum::{cast::As, types::U256, BTryFrom};
use schemars::{gen::SchemaGenerator, schema::Schema, JsonSchema};
use serde::{de::Error as _, Deserialize, Deserializer, Serialize, Serializer};

use crate::cw::{StdError, StdResult, Uint256};

#[derive(Clone, Copy, Debug, Default, Eq, Ord, PartialEq, PartialOrd)]
pub struct LegacyDec(I512);

const PRECISION: I512 = I512::parse_str_radix("1000000000000000000", 10);
const WIDE_PRECISION: I1024 =
    I1024::parse_str_radix("1000000000000000000", 10);

fn overflow() -> StdError {
    StdError::generic_err("Int overflow")
}

impl LegacyDec {
    pub const ZERO: Self = Self(I512::ZERO);
    pub const ONE: Self = Self(PRECISION);

    /// The value times 10^18, which is what the Go module stores.
    pub fn from_atomics(text: &str) -> StdResult<Self> {
        let digits = text.strip_prefix('-').unwrap_or(text);
        if digits.is_empty() || !digits.bytes().all(|b| b.is_ascii_digit()) {
            return Err(StdError::generic_err("invalid decimal"));
        }
        Self::checked(text.parse().map_err(|_| overflow())?)
    }

    pub fn atomics(self) -> String {
        self.0.to_string()
    }

    pub fn from_int(value: impl Into<Uint256>) -> Self {
        Self(widen(value) * PRECISION)
    }

    pub fn is_zero(self) -> bool {
        self.0 == I512::ZERO
    }

    pub fn is_negative(self) -> bool {
        self.0 < I512::ZERO
    }

    pub fn is_positive(self) -> bool {
        self.0 > I512::ZERO
    }

    fn checked(value: I512) -> StdResult<Self> {
        // Go accepts magnitudes up to 2^256 * 10^18 - 1.
        let limit = (I512::ONE << 256u32) * PRECISION - I512::ONE;
        if value > limit || value < -limit {
            return Err(overflow());
        }
        Ok(Self(value))
    }

    fn narrow(value: I1024) -> StdResult<Self> {
        Self::checked(
            <I512 as BTryFrom<I1024>>::try_from(value).map_err(|_| overflow())?,
        )
    }

    fn wide(self) -> I1024 {
        self.0.as_()
    }

    pub fn add(self, other: Self) -> StdResult<Self> {
        Self::checked(self.0 + other.0)
    }

    pub fn sub(self, other: Self) -> StdResult<Self> {
        Self::checked(self.0 - other.0)
    }

    /// Rounds half to even.
    pub fn mul(self, other: Self) -> StdResult<Self> {
        Self::narrow(chop_round(self.wide() * other.wide()))
    }

    pub fn mul_truncate(self, other: Self) -> StdResult<Self> {
        Self::narrow(self.wide() * other.wide() / WIDE_PRECISION)
    }

    pub fn mul_int(self, other: impl Into<Uint256>) -> StdResult<Self> {
        Self::checked(
            self.0
                .checked_mul(widen(other))
                .ok_or_else(overflow)?,
        )
    }

    fn scaled(self, other: Self) -> StdResult<I512> {
        if other.is_zero() {
            return Err(StdError::generic_err("division by zero"));
        }
        self.0.checked_mul(PRECISION).ok_or_else(overflow)
    }

    /// Truncates at 36 decimals and then rounds half to even at 18, as Go does.
    pub fn quo(self, other: Self) -> StdResult<Self> {
        let numerator = self
            .scaled(other)?
            .checked_mul(PRECISION)
            .ok_or_else(overflow)?;
        Self::checked(chop_round_narrow(numerator / other.0))
    }

    pub fn quo_truncate(self, other: Self) -> StdResult<Self> {
        Self::checked(self.scaled(other)? / other.0)
    }

    pub fn quo_round_up(self, other: Self) -> StdResult<Self> {
        let numerator = self.scaled(other)?;
        let quotient = numerator / other.0;
        let remainder = numerator % other.0;
        // Go tests the sign of the truncated quotient, so a quotient of zero
        // counts as positive.
        let same_sign = (quotient < I512::ZERO) == other.is_negative();
        let up = (remainder > I512::ZERO && same_sign)
            || (remainder < I512::ZERO && !same_sign);
        Self::checked(if up { quotient + I512::ONE } else { quotient })
    }

    pub fn quo_int(self, other: impl Into<Uint256>) -> StdResult<Self> {
        let other = widen(other);
        if other == I512::ZERO {
            return Err(StdError::generic_err("division by zero"));
        }
        Ok(Self(self.0 / other))
    }

    /// The integer part. Errors when it is negative or over 256 bits.
    pub fn truncate_int(self) -> StdResult<Uint256> {
        to_int(self.0 / PRECISION)
    }

    /// The nearest integer, half to even.
    pub fn round_int(self) -> StdResult<Uint256> {
        to_int(chop_round_narrow(self.0))
    }
}

fn widen(value: impl Into<Uint256>) -> I512 {
    value.into().0.as_()
}

fn to_int(value: I512) -> StdResult<Uint256> {
    <U256 as BTryFrom<I512>>::try_from(value)
        .map(Uint256)
        .map_err(|_| overflow())
}

macro_rules! chop_round {
    ($name:ident, $int:ty, $precision:expr) => {
        fn $name(value: $int) -> $int {
            let two = <$int>::ONE + <$int>::ONE;
            let abs = value.abs();
            let quotient = abs / $precision;
            let remainder = abs % $precision;
            let half = $precision / two;
            let up = remainder > half
                || (remainder == half && quotient % two != <$int>::ZERO);
            let rounded = if up { quotient + <$int>::ONE } else { quotient };
            if value < <$int>::ZERO {
                -rounded
            } else {
                rounded
            }
        }
    };
}
chop_round!(chop_round, I1024, WIDE_PRECISION);
chop_round!(chop_round_narrow, I512, PRECISION);

impl fmt::Display for LegacyDec {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let sign = if self.is_negative() { "-" } else { "" };
        let abs = self.0.abs();
        write!(f, "{sign}{}.{:0>18}", abs / PRECISION, (abs % PRECISION).to_string())
    }
}

impl FromStr for LegacyDec {
    type Err = StdError;

    fn from_str(text: &str) -> StdResult<Self> {
        let invalid = || StdError::generic_err("invalid decimal");
        let unsigned = text.strip_prefix('-').unwrap_or(text);
        let (whole, fraction) = match unsigned.split_once('.') {
            Some((_, "")) => return Err(invalid()),
            Some(parts) => parts,
            None => (unsigned, ""),
        };
        if whole.is_empty()
            || fraction.len() > 18
            || !whole.bytes().chain(fraction.bytes()).all(|b| b.is_ascii_digit())
        {
            return Err(invalid());
        }
        let value: I512 = format!("{whole}{fraction:0<18}")
            .parse()
            .map_err(|_| overflow())?;
        Self::checked(if text.starts_with('-') { -value } else { value })
    }
}

impl Serialize for LegacyDec {
    fn serialize<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        s.collect_str(self)
    }
}

impl<'de> Deserialize<'de> for LegacyDec {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        String::deserialize(d)?.parse().map_err(D::Error::custom)
    }
}

impl JsonSchema for LegacyDec {
    fn schema_name() -> String {
        "LegacyDec".to_string()
    }

    fn json_schema(generator: &mut SchemaGenerator) -> Schema {
        String::json_schema(generator)
    }
}

#[cfg(test)]
#[path = "legacy_dec_test.rs"]
mod tests;
