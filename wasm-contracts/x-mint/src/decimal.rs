// LegacyDec uses signed fixed point with 18 decimals and rounds ties to even.
use bnum::types::I1024;
use nibiru_std::cw::{StdError, StdResult};

#[derive(Clone, Copy, PartialEq, PartialOrd)]
pub(crate) struct LegacyDec(I1024);

const PRECISION: u64 = 1_000_000_000_000_000_000;

impl LegacyDec {
    pub(crate) const ZERO: Self = Self(I1024::ZERO);

    pub(crate) fn integer(value: i64) -> Self {
        Self(I1024::from(value) * I1024::from(PRECISION))
    }

    pub(crate) fn parse(text: &str) -> StdResult<Self> {
        let unsigned = text.strip_prefix('-').unwrap_or(text);
        let (whole, fraction) = match unsigned.split_once('.') {
            Some((whole, fraction)) if !fraction.is_empty() => (whole, fraction),
            Some(_) => {
                return Err(StdError::generic_err("empty decimal fraction"))
            }
            None => (unsigned, ""),
        };
        let digits = whole.strip_prefix('+').unwrap_or(whole);
        if digits.is_empty()
            || !digits
                .bytes()
                .chain(fraction.bytes())
                .all(|b| b.is_ascii_digit())
            || fraction.len() > 18
        {
            return Err(StdError::generic_err("invalid LegacyDec"));
        }
        // The SDK parses the joined digits before applying the leading minus.
        let joined = format!("{whole}{fraction:0<18}");
        let value: I1024 = joined
            .parse()
            .map_err(|_| StdError::generic_err("invalid LegacyDec"))?;
        Self::checked(if text.starts_with('-') { -value } else { value })
    }

    pub(crate) fn format(self) -> String {
        let scale = I1024::from(PRECISION);
        let sign = if self.0 < I1024::ZERO { "-" } else { "" };
        let abs = self.0.abs();
        format!("{sign}{}.{:018}", abs / scale, abs % scale)
    }

    fn checked(value: I1024) -> StdResult<Self> {
        // Two in-range atomics multiply to at most 632 bits.
        let limit = (I1024::ONE << 256u32) * I1024::from(PRECISION) - I1024::ONE;
        if value > limit || value < -limit {
            return Err(StdError::generic_err("LegacyDec overflow"));
        }
        Ok(Self(value))
    }

    pub(crate) fn add(self, other: Self) -> StdResult<Self> {
        Self::checked(self.0 + other.0)
    }

    fn round(value: I1024) -> StdResult<Self> {
        let scale = I1024::from(PRECISION);
        let abs = value.abs();
        let quotient = abs / scale;
        let remainder = abs % scale;
        let round_up = remainder > scale / I1024::from(2u8)
            || (remainder == scale / I1024::from(2u8)
                && quotient % I1024::from(2u8) != I1024::ZERO);
        let result = if round_up {
            quotient + I1024::ONE
        } else {
            quotient
        };
        Self::checked(if value < I1024::ZERO { -result } else { result })
    }

    pub(crate) fn mul(self, other: Self) -> StdResult<Self> {
        Self::round(self.0 * other.0)
    }

    pub(crate) fn quo(self, other: Self) -> StdResult<Self> {
        if other == Self::ZERO {
            return Err(StdError::generic_err("LegacyDec division by zero"));
        }
        let scale = I1024::from(PRECISION);
        Self::round(self.0 * scale * scale / other.0)
    }

    pub(crate) fn pow(mut self, mut exponent: usize) -> StdResult<Self> {
        if exponent == 0 {
            return Ok(Self::integer(1));
        }
        let mut factor = Self::integer(1);
        while exponent > 1 {
            if exponent % 2 != 0 {
                factor = factor.mul(self)?;
            }
            exponent /= 2;
            self = self.mul(self)?;
        }
        self.mul(factor)
    }

    pub(crate) fn trunc(self) -> String {
        (self.0 / I1024::from(PRECISION)).to_string()
    }
}
