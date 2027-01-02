use super::{ExtRawRequest, Module, RawRead};
use crate::cw::{StdError, StdResult, Uint256};
use crate::proto::cosmos::{
    base::v1beta1::Coin,
    slashing::v1beta1::ValidatorSigningInfo,
    staking::v1beta1::{Delegation, Validator},
};
use bech32::{FromBase32, Variant};
use prost::Message;
use std::borrow::Cow;

fn address(key: &mut Vec<u8>, input: &str, prefix: &str) -> StdResult<()> {
    let invalid = || StdError::generic_err("invalid module address");
    let (hrp, data, variant) = bech32::decode(input).map_err(|_| invalid())?;
    let bytes = Vec::<u8>::from_base32(&data).map_err(|_| invalid())?;
    if hrp != prefix
        || variant != Variant::Bech32
        || !matches!(bytes.len(), 20 | 32)
    {
        return Err(invalid());
    }
    key.push(bytes.len() as u8);
    key.extend(bytes);
    Ok(())
}

fn denom(key: &mut Vec<u8>, name: &str) -> StdResult<()> {
    let bytes = name.as_bytes();
    if !(3..=128).contains(&bytes.len())
        || !bytes[0].is_ascii_alphabetic()
        || !bytes
            .iter()
            .all(|b| b.is_ascii_alphanumeric() || b"/:._-".contains(b))
    {
        return Err(StdError::generic_err("invalid bank denomination"));
    }
    key.extend(bytes);
    Ok(())
}

// Only accept canonical unsigned SDK amounts. In particular a leading
// zero on a multi-digit value can select octal in Go's integer parser.
fn amount(bytes: &[u8]) -> Option<Uint256> {
    if bytes.is_empty()
        || (bytes.len() > 1 && bytes[0] == b'0')
        || !bytes.iter().all(u8::is_ascii_digit)
    {
        return None;
    }
    std::str::from_utf8(bytes).ok()?.parse().ok()
}

fn typed<T>(
    value: Option<&[u8]>,
    decode: impl FnOnce(&[u8]) -> Option<T>,
) -> RawRead<T> {
    match value {
        None => RawRead::Missing,
        Some(bytes) => {
            decode(bytes).map_or(RawRead::DecodeError, RawRead::Value)
        }
    }
}

/// Stored account amounts, including legacy protobuf coins.
pub struct BankBalances<'a, A> {
    accounts: &'a [A],
    denom: &'a str,
}

impl<'a, A: AsRef<str>> BankBalances<'a, A> {
    pub fn new(accounts: &'a [A], denom: &'a str) -> Self {
        Self { accounts, denom }
    }
}

impl<A: AsRef<str>> ExtRawRequest for BankBalances<'_, A> {
    type Output = Vec<RawRead<Uint256>>;
    fn count(&self) -> usize {
        self.accounts.len()
    }
    fn key(&self, index: usize) -> StdResult<(Module, Cow<'_, [u8]>)> {
        let mut key = vec![0x02];
        address(&mut key, self.accounts[index].as_ref(), "nibi")?;
        denom(&mut key, self.denom)?;
        Ok((Module::Bank, Cow::Owned(key)))
    }
    fn push(&self, _: usize, value: Option<&[u8]>, out: &mut Self::Output) {
        out.push(typed(value, |bytes| {
            amount(bytes).or_else(|| {
                let coin = Coin::decode(bytes).ok()?;
                if coin.denom != self.denom {
                    return None;
                }
                amount(coin.amount.as_bytes())
            })
        }));
    }
}

pub struct BankSupply<'a, D>(&'a [D]);

impl<'a, D: AsRef<str>> BankSupply<'a, D> {
    pub fn new(denoms: &'a [D]) -> Self {
        Self(denoms)
    }
}

impl<D: AsRef<str>> ExtRawRequest for BankSupply<'_, D> {
    type Output = Vec<RawRead<Uint256>>;
    fn count(&self) -> usize {
        self.0.len()
    }
    fn key(&self, index: usize) -> StdResult<(Module, Cow<'_, [u8]>)> {
        let mut key = vec![0x00];
        denom(&mut key, self.0[index].as_ref())?;
        Ok((Module::Bank, Cow::Owned(key)))
    }
    fn push(&self, _: usize, value: Option<&[u8]>, out: &mut Self::Output) {
        out.push(typed(value, amount));
    }
}

pub struct StakingValidators<'a, A>(&'a [A]);

impl<'a, A: AsRef<str>> StakingValidators<'a, A> {
    pub fn new(operators: &'a [A]) -> Self {
        Self(operators)
    }
}

impl<A: AsRef<str>> ExtRawRequest for StakingValidators<'_, A> {
    type Output = Vec<RawRead<Validator>>;
    fn count(&self) -> usize {
        self.0.len()
    }
    fn key(&self, index: usize) -> StdResult<(Module, Cow<'_, [u8]>)> {
        let mut key = vec![0x21];
        address(&mut key, self.0[index].as_ref(), "nibivaloper")?;
        Ok((Module::Staking, Cow::Owned(key)))
    }
    fn push(&self, index: usize, value: Option<&[u8]>, out: &mut Self::Output) {
        out.push(typed(value, |bytes| {
            Validator::decode(bytes).ok().filter(|v| {
                v.operator_address
                    .eq_ignore_ascii_case(self.0[index].as_ref())
            })
        }));
    }
}

/// Pairs of delegator and validator addresses. Stored shares are SDK
/// decimal atomics, not the keeper's converted token balance.
pub struct StakingDelegations<'a, A, B>(&'a [(A, B)]);

impl<'a, A: AsRef<str>, B: AsRef<str>> StakingDelegations<'a, A, B> {
    pub fn new(pairs: &'a [(A, B)]) -> Self {
        Self(pairs)
    }
}

impl<A: AsRef<str>, B: AsRef<str>> ExtRawRequest
    for StakingDelegations<'_, A, B>
{
    type Output = Vec<RawRead<Delegation>>;
    fn count(&self) -> usize {
        self.0.len()
    }
    fn key(&self, index: usize) -> StdResult<(Module, Cow<'_, [u8]>)> {
        let mut key = vec![0x31];
        let (account, operator) = &self.0[index];
        address(&mut key, account.as_ref(), "nibi")?;
        address(&mut key, operator.as_ref(), "nibivaloper")?;
        Ok((Module::Staking, Cow::Owned(key)))
    }
    fn push(&self, index: usize, value: Option<&[u8]>, out: &mut Self::Output) {
        let (account, operator) = &self.0[index];
        out.push(typed(value, |bytes| {
            Delegation::decode(bytes).ok().filter(|d| {
                d.delegator_address.eq_ignore_ascii_case(account.as_ref())
                    && d.validator_address
                        .eq_ignore_ascii_case(operator.as_ref())
            })
        }));
    }
}

pub struct SlashingSigningInfos<'a, A>(&'a [A]);

impl<'a, A: AsRef<str>> SlashingSigningInfos<'a, A> {
    pub fn new(consensus: &'a [A]) -> Self {
        Self(consensus)
    }
}

impl<A: AsRef<str>> ExtRawRequest for SlashingSigningInfos<'_, A> {
    type Output = Vec<RawRead<ValidatorSigningInfo>>;
    fn count(&self) -> usize {
        self.0.len()
    }
    fn key(&self, index: usize) -> StdResult<(Module, Cow<'_, [u8]>)> {
        let mut key = vec![0x01];
        address(&mut key, self.0[index].as_ref(), "nibivalcons")?;
        Ok((Module::Slashing, Cow::Owned(key)))
    }
    fn push(&self, index: usize, value: Option<&[u8]>, out: &mut Self::Output) {
        out.push(typed(value, |bytes| {
            ValidatorSigningInfo::decode(bytes).ok().filter(|s| {
                s.address.eq_ignore_ascii_case(self.0[index].as_ref())
            })
        }));
    }
}
