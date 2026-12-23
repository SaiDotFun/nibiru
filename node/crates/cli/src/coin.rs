//! Coins as users type them, such as `12unibi,0.5ibc/ABC`.

use anyhow::{anyhow, bail, ensure, Context, Result};
use nibiru_node_fees::{validate_denom, Coin};
use nibiru_node_tx::U256;

/// An amount in units of 10^-18.
#[derive(Clone, Debug, PartialEq)]
pub struct DecCoin {
    pub denom: String,
    pub atoms: U256,
}

const DECIMALS: usize = 18;

fn one() -> U256 {
    U256::from(10).pow(U256::from(DECIMALS))
}

impl DecCoin {
    /// The price of `gas` units, rounded up.
    pub fn times(&self, gas: u64) -> Result<Coin> {
        let total = self.atoms.checked_mul(U256::from(gas)).context("fee is too large")?;
        Ok(Coin::new(self.denom.clone(), total.div_ceil(one())))
    }
}

fn parse_dec_coin(text: &str) -> Result<DecCoin> {
    let text = text.trim();
    let invalid = || anyhow!("invalid decimal coin expression: {text}");
    let at = text.find(|c: char| c != '.' && !c.is_ascii_digit()).ok_or_else(invalid)?;
    let (amount, denom) = (&text[..at], text[at..].trim_start());
    validate_denom(denom).map_err(|_| invalid())?;
    let (whole, fraction) = match amount.split_once('.') {
        Some((_, "")) => return Err(invalid()),
        Some((whole, fraction)) => (whole, fraction),
        None => (amount, ""),
    };
    ensure!(!(amount.is_empty() || fraction.contains('.')), invalid());
    ensure!(
        fraction.len() <= DECIMALS,
        "failed to parse decimal coin amount: {amount}: value exceeds max precision by {} decimal \
         places: max precision {DECIMALS}",
        fraction.len() - DECIMALS
    );
    // shortcut: amounts above about 10^59 do not fit, use a wider integer if a
    // bank coin ever needs them.
    let atoms = U256::from_str_radix(&format!("{whole}{fraction:0<DECIMALS$}"), 10)
        .map_err(|_| anyhow!("coin amount is too large: {amount}"))?;
    Ok(DecCoin { denom: denom.into(), atoms })
}

/// Sorted by denomination, without zero amounts. The empty text is no coins.
pub fn parse_dec_coins(text: &str) -> Result<Vec<DecCoin>> {
    let text = text.trim();
    if text.is_empty() {
        return Ok(vec![]);
    }
    let mut coins = text.split(',').map(parse_dec_coin).collect::<Result<Vec<_>>>()?;
    coins.retain(|c| !c.atoms.is_zero());
    coins.sort_by(|a, b| a.denom.cmp(&b.denom));
    if let Some(pair) = coins.windows(2).find(|p| p[0].denom == p[1].denom) {
        bail!("duplicate denomination {}", pair[0].denom);
    }
    Ok(coins)
}

fn truncate(coin: DecCoin) -> Coin {
    Coin::new(coin.denom, coin.atoms / one())
}

/// Whole coins. Go drops the fraction.
pub fn parse_coins(text: &str) -> Result<Vec<Coin>> {
    Ok(parse_dec_coins(text)?.into_iter().map(truncate).collect())
}

pub fn parse_coin(text: &str) -> Result<Coin> {
    parse_dec_coin(text).map(truncate)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn coins_are_sorted_and_truncated() {
        let text = |s: &str| {
            parse_coins(s).map(|c| c.iter().map(Coin::to_string).collect::<Vec<_>>().join(","))
        };
        assert_eq!(text(" 7unibi, 1.9ibc/AB ,0foo").unwrap(), "1ibc/AB,7unibi");
        assert_eq!(text(".5unibi").unwrap(), "0unibi");
        assert_eq!(text("").unwrap(), "");
        for bad in ["5", "unibi", "1.unibi", "1.2.3unibi", "-1unibi", "1un", "1unibi,2unibi"] {
            assert!(text(bad).is_err(), "{bad}");
        }
        assert!(text("0.1234567890123456789unibi").is_err());
    }

    #[test]
    fn a_fee_is_rounded_up() {
        let price = &parse_dec_coins("0.025unibi").unwrap()[0];
        assert_eq!(price.times(200_000).unwrap(), Coin::new("unibi", U256::from(5000)));
        assert_eq!(price.times(200_001).unwrap(), Coin::new("unibi", U256::from(5001)));
    }
}
