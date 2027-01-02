use std::str::FromStr;

use nibiru_std::cw::{Coin, Decimal256, Uint128, Uint256};

use crate::{error::ContractError, msg::Params};

impl Params {
    /// Accepts what the SDK's `Params.ValidateBasic` accepts.
    pub fn validate(&self) -> Result<(), ContractError> {
        let invalid = |what: &str| ContractError::InvalidParams(what.to_owned());

        if self.min_deposit.is_empty() || !valid_coins(&self.min_deposit) {
            return Err(invalid("min_deposit"));
        }

        for (name, period) in [
            ("max_deposit_period_nanos", self.max_deposit_period_nanos),
            ("voting_period_nanos", self.voting_period_nanos),
        ] {
            if period.is_zero() || period.u64() > i64::MAX as u64 {
                return Err(invalid(name));
            }
        }

        for (name, value, may_be_zero) in [
            ("quorum", &self.quorum, true),
            ("threshold", &self.threshold, false),
            ("veto_threshold", &self.veto_threshold, false),
            (
                "min_initial_deposit_ratio",
                &self.min_initial_deposit_ratio,
                true,
            ),
        ] {
            let value =
                Decimal256::from_str(value).map_err(|_| invalid(name))?;
            if value > Decimal256::one() || (value.is_zero() && !may_be_zero) {
                return Err(invalid(name));
            }
        }
        Ok(())
    }

    /// Checks a new proposal's first deposit against the required share of the
    /// minimum deposit.
    pub fn check_initial_deposit(
        &self,
        deposit: &[Coin],
    ) -> Result<(), ContractError> {
        let ratio = Decimal256::from_str(&self.min_initial_deposit_ratio)?;
        if ratio.is_zero() {
            return Ok(());
        }
        let need: Vec<(&str, Uint256)> = self
            .min_deposit
            .iter()
            .map(|coin| (coin.denom.as_str(), mul_round(coin.amount, ratio)))
            .collect();
        if covers(deposit, &need) {
            return Ok(());
        }
        Err(ContractError::MinDepositTooSmall {
            got: format_coins(deposit),
            need: need
                .iter()
                .map(|(denom, amount)| format!("{amount}{denom}"))
                .collect::<Vec<_>>()
                .join(","),
        })
    }

    pub fn min_deposit_reached(&self, total: &[Coin]) -> bool {
        let need: Vec<(&str, Uint256)> = self
            .min_deposit
            .iter()
            .map(|coin| (coin.denom.as_str(), coin.amount.into()))
            .collect();
        covers(total, &need)
    }

    pub fn check_deposit_denoms(
        &self,
        deposit: &[Coin],
    ) -> Result<(), ContractError> {
        for coin in deposit {
            if !self.min_deposit.iter().any(|min| min.denom == coin.denom) {
                return Err(ContractError::InvalidDepositDenom(
                    coin.denom.clone(),
                ));
            }
        }
        Ok(())
    }
}

/// `sdk.Coins.IsAllGTE`: an empty set covers nothing, even zero amounts.
fn covers(coins: &[Coin], need: &[(&str, Uint256)]) -> bool {
    if coins.is_empty() {
        return need.is_empty();
    }
    need.iter().all(|(denom, amount)| {
        let have = coins
            .iter()
            .find(|coin| coin.denom == *denom)
            .map_or(Uint256::zero(), |coin| coin.amount.into());
        have >= *amount
    })
}

/// `amount * ratio` rounded to the nearest integer, with ties to even.
fn mul_round(amount: Uint128, ratio: Decimal256) -> Uint256 {
    let scale = Uint256::from(10u128.pow(Decimal256::DECIMAL_PLACES));
    let product = Uint256::from(amount) * ratio.atomics();
    let (quotient, remainder) = (product / scale, product % scale);
    let half = scale / Uint256::from(2u8);
    let odd = !(quotient % Uint256::from(2u8)).is_zero();
    if remainder > half || (remainder == half && odd) {
        quotient + Uint256::one()
    } else {
        quotient
    }
}

/// `sdk.Coins.IsValid`: sorted by denom, no duplicates, no zero amounts.
pub fn valid_coins(coins: &[Coin]) -> bool {
    coins
        .iter()
        .all(|coin| !coin.amount.is_zero() && valid_denom(&coin.denom))
        && coins.windows(2).all(|pair| pair[0].denom < pair[1].denom)
}

fn valid_denom(denom: &str) -> bool {
    (3..=128).contains(&denom.len())
        && denom.starts_with(|c: char| c.is_ascii_alphabetic())
        && denom
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"/:._-".contains(&b))
}

/// `sdk.Coins.String`.
pub fn format_coins(coins: &[Coin]) -> String {
    let coins: Vec<String> = coins.iter().map(Coin::to_string).collect();
    coins.join(",")
}
