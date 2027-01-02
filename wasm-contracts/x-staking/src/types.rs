//! Staking records. JSON uses bech32 addresses, decimal strings and nanosecond
//! timestamps. Storage uses the protobuf bytes of the Go module.
use std::{fmt, str::FromStr};

use bech32::{FromBase32, ToBase32, Variant};
use nibiru_std::cw::{StdError, StdResult, Timestamp, Uint128, Uint64};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::legacy_dec::LegacyDec;
use nibiru_std::proto::cosmos::staking::v1beta1 as pb;
use prost::Message;
use schemars::{gen::SchemaGenerator, schema::Schema, JsonSchema};
use serde::{de::Error as _, Deserialize, Deserializer, Serialize, Serializer};
use sha2::{Digest, Sha256};

use crate::error::{ContractError, ContractResult};

/// Tokens per unit of consensus power.
pub const POWER_REDUCTION: u128 = 1_000_000;

const ED25519_TYPE_URL: &str = "/cosmos.crypto.ed25519.PubKey";

macro_rules! address {
    ($name:ident, $prefix:literal, $doc:literal) => {
        #[doc = $doc]
        #[derive(Clone, Debug, Eq, Hash, Ord, PartialEq, PartialOrd)]
        pub struct $name(pub Vec<u8>);

        impl fmt::Display for $name {
            fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                bech32::encode_to_fmt(
                    f,
                    $prefix,
                    self.0.to_base32(),
                    Variant::Bech32,
                )
                .map_err(|_| fmt::Error)?
            }
        }

        impl FromStr for $name {
            type Err = StdError;

            fn from_str(text: &str) -> StdResult<Self> {
                let invalid =
                    || StdError::generic_err(concat!("invalid ", $prefix, " address"));
                let (prefix, words, variant) =
                    bech32::decode(text).map_err(|_| invalid())?;
                let bytes = Vec::from_base32(&words).map_err(|_| invalid())?;
                if prefix != $prefix
                    || variant != Variant::Bech32
                    || bytes.is_empty()
                    || bytes.len() > 255
                {
                    return Err(invalid());
                }
                Ok(Self(bytes))
            }
        }

        impl Serialize for $name {
            fn serialize<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
                s.collect_str(self)
            }
        }

        impl<'de> Deserialize<'de> for $name {
            fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
                String::deserialize(d)?.parse().map_err(D::Error::custom)
            }
        }

        impl JsonSchema for $name {
            fn schema_name() -> String {
                stringify!($name).to_string()
            }

            fn json_schema(generator: &mut SchemaGenerator) -> Schema {
                String::json_schema(generator)
            }
        }
    };
}

address!(AccAddr, "nibi", "An account: a user, a contract or a module.");
address!(ValAddr, "nibivaloper", "A validator operator.");
address!(ConsAddr, "nibivalcons", "The hash of a validator's consensus key.");

impl ValAddr {
    /// The operator's own account.
    pub fn account(&self) -> AccAddr {
        AccAddr(self.0.clone())
    }
}

/// A protobuf-encoded storage value.
pub trait Record: Sized {
    type Proto: Message + Default;
    fn to_proto(&self) -> Self::Proto;
    fn from_proto(proto: Self::Proto) -> StdResult<Self>;

    fn encode(&self) -> Vec<u8> {
        self.to_proto().encode_to_vec()
    }

    fn decode(bytes: &[u8]) -> StdResult<Self> {
        Self::from_proto(Self::Proto::decode(bytes).map_err(corrupt)?)
    }
}

fn corrupt(error: impl fmt::Display) -> StdError {
    StdError::generic_err(format!("invalid staking record: {error}"))
}

fn required<T>(field: Option<T>) -> StdResult<T> {
    field.ok_or_else(|| corrupt("missing field"))
}

fn time_to_proto(time: Timestamp) -> Option<prost_types::Timestamp> {
    Some(prost_types::Timestamp {
        seconds: time.seconds() as i64,
        nanos: time.subsec_nanos() as i32,
    })
}

fn time_from_proto(
    time: Option<prost_types::Timestamp>,
) -> StdResult<Timestamp> {
    let time = required(time)?;
    let seconds = u64::try_from(time.seconds).map_err(corrupt)?;
    let nanos = u64::try_from(time.nanos).map_err(corrupt)?;
    seconds
        .checked_mul(1_000_000_000)
        .and_then(|total| total.checked_add(nanos))
        .map(Timestamp::from_nanos)
        .ok_or_else(|| corrupt("time out of range"))
}

fn int(text: &str) -> StdResult<Uint128> {
    text.parse().map(Uint128::new).map_err(corrupt)
}

fn not_held(ref_count: i64) -> StdResult<()> {
    // Only interchain security placed holds, and Nibiru never ran it.
    if ref_count != 0 {
        return Err(corrupt("unbonding is on hold"));
    }
    Ok(())
}

#[cw_serde]
#[derive(Copy, Eq)]
pub enum BondStatus {
    Unbonded,
    Unbonding,
    Bonded,
}

#[cw_serde]
#[derive(Default)]
pub struct Description {
    pub moniker: String,
    pub identity: String,
    pub website: String,
    pub security_contact: String,
    pub details: String,
}

const DO_NOT_MODIFY: &str = "[do-not-modify]";

impl Description {
    pub fn update(&self, new: Description) -> ContractResult<Description> {
        let pick = |old: &String, new: String| {
            if new == DO_NOT_MODIFY {
                old.clone()
            } else {
                new
            }
        };
        let merged = Description {
            moniker: pick(&self.moniker, new.moniker),
            identity: pick(&self.identity, new.identity),
            website: pick(&self.website, new.website),
            security_contact: pick(&self.security_contact, new.security_contact),
            details: pick(&self.details, new.details),
        };
        merged.ensure_length()?;
        Ok(merged)
    }

    pub fn ensure_length(&self) -> ContractResult<()> {
        for (name, value, max) in [
            ("moniker", &self.moniker, 70),
            ("identity", &self.identity, 3000),
            ("website", &self.website, 140),
            ("security contact", &self.security_contact, 140),
            ("details", &self.details, 280),
        ] {
            if value.len() > max {
                return Err(ContractError::InvalidRequest(format!(
                    "invalid {name} length; got: {}, max: {max}",
                    value.len()
                )));
            }
        }
        Ok(())
    }
}

#[cw_serde]
pub struct CommissionRates {
    pub rate: LegacyDec,
    pub max_rate: LegacyDec,
    pub max_change_rate: LegacyDec,
}

impl CommissionRates {
    pub fn validate(&self) -> ContractResult<()> {
        if self.max_rate.is_negative() {
            Err(ContractError::CommissionNegative)
        } else if self.max_rate > LegacyDec::ONE {
            Err(ContractError::CommissionHuge)
        } else if self.rate.is_negative() {
            Err(ContractError::CommissionNegative)
        } else if self.rate > self.max_rate {
            Err(ContractError::CommissionGtMaxRate)
        } else if self.max_change_rate.is_negative() {
            Err(ContractError::CommissionChangeRateNegative)
        } else if self.max_change_rate > self.max_rate {
            Err(ContractError::CommissionChangeRateGtMaxRate)
        } else {
            Ok(())
        }
    }
}

#[cw_serde]
pub struct Commission {
    pub commission_rates: CommissionRates,
    pub update_time: Timestamp,
}

impl Commission {
    pub fn validate_new_rate(
        &self,
        new_rate: LegacyDec,
        now: Timestamp,
    ) -> ContractResult<()> {
        const DAY_NANOS: u64 = 24 * 3600 * 1_000_000_000;
        let rates = &self.commission_rates;
        if now.nanos().saturating_sub(self.update_time.nanos()) < DAY_NANOS {
            Err(ContractError::CommissionUpdateTime)
        } else if new_rate.is_negative() {
            Err(ContractError::CommissionNegative)
        } else if new_rate > rates.max_rate {
            Err(ContractError::CommissionGtMaxRate)
        } else if new_rate.sub(rates.rate)? > rates.max_change_rate {
            Err(ContractError::CommissionGtMaxChangeRate)
        } else {
            Ok(())
        }
    }
}

#[cw_serde]
pub struct Validator {
    pub operator: ValAddr,
    /// Raw ed25519 key, the only consensus key type Nibiru accepts.
    pub consensus_pubkey: [u8; 32],
    pub jailed: bool,
    pub status: BondStatus,
    pub tokens: Uint128,
    pub delegator_shares: LegacyDec,
    pub description: Description,
    pub unbonding_height: i64,
    pub unbonding_time: Timestamp,
    pub commission: Commission,
    pub min_self_delegation: Uint128,
    pub unbonding_ids: Vec<u64>,
}

impl Validator {
    pub fn new(
        operator: ValAddr,
        consensus_pubkey: [u8; 32],
        description: Description,
        commission: Commission,
        min_self_delegation: Uint128,
    ) -> Self {
        Self {
            operator,
            consensus_pubkey,
            jailed: false,
            status: BondStatus::Unbonded,
            tokens: Uint128::zero(),
            delegator_shares: LegacyDec::ZERO,
            description,
            unbonding_height: 0,
            unbonding_time: Timestamp::from_nanos(0),
            commission,
            min_self_delegation,
            unbonding_ids: vec![],
        }
    }

    pub fn cons_addr(&self) -> ConsAddr {
        cons_addr(&self.consensus_pubkey)
    }

    pub fn is_bonded(&self) -> bool {
        self.status == BondStatus::Bonded
    }

    pub fn is_unbonding(&self) -> bool {
        self.status == BondStatus::Unbonding
    }

    pub fn is_unbonded(&self) -> bool {
        self.status == BondStatus::Unbonded
    }

    /// The pool that holds this validator's tokens.
    pub fn pool(&self) -> Pool {
        if self.is_bonded() {
            Pool::Bonded
        } else {
            Pool::NotBonded
        }
    }

    /// Shares exist but the tokens were slashed to zero.
    pub fn invalid_ex_rate(&self) -> bool {
        self.tokens.is_zero() && self.delegator_shares.is_positive()
    }

    /// Consensus power once bonded, whatever the current status.
    pub fn potential_power(&self) -> StdResult<i64> {
        i64::try_from(self.tokens.u128() / POWER_REDUCTION)
            .map_err(|_| StdError::generic_err("Int64() out of bound"))
    }

    pub fn tokens_from_shares(&self, shares: LegacyDec) -> StdResult<LegacyDec> {
        shares.mul_int(self.tokens)?.quo(self.delegator_shares)
    }

    pub fn tokens_from_shares_truncated(
        &self,
        shares: LegacyDec,
    ) -> StdResult<LegacyDec> {
        shares
            .mul_int(self.tokens)?
            .quo_truncate(self.delegator_shares)
    }

    pub fn shares_from_tokens(
        &self,
        amount: Uint128,
    ) -> ContractResult<LegacyDec> {
        if self.tokens.is_zero() {
            return Err(ContractError::InsufficientShares);
        }
        Ok(self
            .delegator_shares
            .mul_int(amount)?
            .quo_int(self.tokens)?)
    }

    pub fn shares_from_tokens_truncated(
        &self,
        amount: Uint128,
    ) -> ContractResult<LegacyDec> {
        if self.tokens.is_zero() {
            return Err(ContractError::InsufficientShares);
        }
        Ok(self
            .delegator_shares
            .mul_int(amount)?
            .quo_truncate(LegacyDec::from_int(self.tokens))?)
    }

    /// Adds tokens and returns the shares issued for them.
    pub fn add_tokens(&mut self, amount: Uint128) -> ContractResult<LegacyDec> {
        // The first delegation sets the exchange rate to one.
        let issued = if self.delegator_shares.is_zero() {
            LegacyDec::from_int(amount)
        } else {
            self.shares_from_tokens(amount)?
        };
        self.tokens = self.tokens.checked_add(amount).map_err(StdError::from)?;
        self.delegator_shares = self.delegator_shares.add(issued)?;
        Ok(issued)
    }

    /// Removes shares and returns the tokens they were worth. The last share
    /// takes whatever rounding left behind.
    pub fn remove_shares(
        &mut self,
        shares: LegacyDec,
    ) -> ContractResult<Uint128> {
        let remaining = self.delegator_shares.sub(shares)?;
        let issued = if remaining.is_zero() {
            self.tokens
        } else {
            whole_tokens(self.tokens_from_shares(shares)?)?
        };
        self.tokens = self.tokens.checked_sub(issued).map_err(StdError::from)?;
        self.delegator_shares = remaining;
        Ok(issued)
    }
}

/// Drops the fraction of a token amount.
pub fn whole_tokens(amount: LegacyDec) -> StdResult<Uint128> {
    Ok(amount.truncate_int()?.try_into()?)
}

/// CometBFT address of an ed25519 key.
pub fn cons_addr(pubkey: &[u8; 32]) -> ConsAddr {
    ConsAddr(Sha256::digest(pubkey)[..20].to_vec())
}

impl Record for Validator {
    type Proto = pb::Validator;

    fn to_proto(&self) -> pb::Validator {
        let rates = &self.commission.commission_rates;
        pb::Validator {
            operator_address: self.operator.to_string(),
            consensus_pubkey: Some(prost_types::Any {
                type_url: ED25519_TYPE_URL.to_string(),
                // The key message has one field: bytes key = 1.
                value: [&[0x0a, 32][..], &self.consensus_pubkey].concat(),
            }),
            jailed: self.jailed,
            status: match self.status {
                BondStatus::Unbonded => pb::BondStatus::Unbonded,
                BondStatus::Unbonding => pb::BondStatus::Unbonding,
                BondStatus::Bonded => pb::BondStatus::Bonded,
            }
            .into(),
            tokens: self.tokens.to_string(),
            delegator_shares: self.delegator_shares.atomics(),
            description: Some(pb::Description {
                moniker: self.description.moniker.clone(),
                identity: self.description.identity.clone(),
                website: self.description.website.clone(),
                security_contact: self.description.security_contact.clone(),
                details: self.description.details.clone(),
            }),
            unbonding_height: self.unbonding_height,
            unbonding_time: time_to_proto(self.unbonding_time),
            commission: Some(pb::Commission {
                commission_rates: Some(pb::CommissionRates {
                    rate: rates.rate.atomics(),
                    max_rate: rates.max_rate.atomics(),
                    max_change_rate: rates.max_change_rate.atomics(),
                }),
                update_time: time_to_proto(self.commission.update_time),
            }),
            min_self_delegation: self.min_self_delegation.to_string(),
            unbonding_on_hold_ref_count: 0,
            unbonding_ids: self.unbonding_ids.clone(),
        }
    }

    fn from_proto(v: pb::Validator) -> StdResult<Self> {
        not_held(v.unbonding_on_hold_ref_count)?;
        let status = match pb::BondStatus::try_from(v.status) {
            Ok(pb::BondStatus::Unbonded) => BondStatus::Unbonded,
            Ok(pb::BondStatus::Unbonding) => BondStatus::Unbonding,
            Ok(pb::BondStatus::Bonded) => BondStatus::Bonded,
            _ => return Err(corrupt("bond status")),
        };
        let key = required(v.consensus_pubkey)?;
        let consensus_pubkey = match key.value.strip_prefix(&[0x0a, 32]) {
            Some(raw) if key.type_url == ED25519_TYPE_URL => {
                raw.try_into().map_err(corrupt)?
            }
            _ => return Err(corrupt("consensus key type")),
        };
        let description = required(v.description)?;
        let commission = required(v.commission)?;
        let rates = required(commission.commission_rates)?;
        Ok(Self {
            operator: v.operator_address.parse()?,
            consensus_pubkey,
            jailed: v.jailed,
            status,
            tokens: int(&v.tokens)?,
            delegator_shares: LegacyDec::from_atomics(&v.delegator_shares)?,
            description: Description {
                moniker: description.moniker,
                identity: description.identity,
                website: description.website,
                security_contact: description.security_contact,
                details: description.details,
            },
            unbonding_height: v.unbonding_height,
            unbonding_time: time_from_proto(v.unbonding_time)?,
            commission: Commission {
                commission_rates: CommissionRates {
                    rate: LegacyDec::from_atomics(&rates.rate)?,
                    max_rate: LegacyDec::from_atomics(&rates.max_rate)?,
                    max_change_rate: LegacyDec::from_atomics(
                        &rates.max_change_rate,
                    )?,
                },
                update_time: time_from_proto(commission.update_time)?,
            },
            min_self_delegation: int(&v.min_self_delegation)?,
            unbonding_ids: v.unbonding_ids,
        })
    }
}

#[cw_serde]
pub struct Delegation {
    pub delegator: AccAddr,
    pub validator: ValAddr,
    pub shares: LegacyDec,
}

impl Record for Delegation {
    type Proto = pb::Delegation;

    fn to_proto(&self) -> pb::Delegation {
        pb::Delegation {
            delegator_address: self.delegator.to_string(),
            validator_address: self.validator.to_string(),
            shares: self.shares.atomics(),
        }
    }

    fn from_proto(d: pb::Delegation) -> StdResult<Self> {
        Ok(Self {
            delegator: d.delegator_address.parse()?,
            validator: d.validator_address.parse()?,
            shares: LegacyDec::from_atomics(&d.shares)?,
        })
    }
}

#[cw_serde]
pub struct UnbondingEntry {
    pub creation_height: i64,
    pub completion_time: Timestamp,
    pub initial_balance: Uint128,
    pub balance: Uint128,
    pub unbonding_id: u64,
}

impl UnbondingEntry {
    pub fn is_mature(&self, now: Timestamp) -> bool {
        self.completion_time <= now
    }
}

#[cw_serde]
pub struct UnbondingDelegation {
    pub delegator: AccAddr,
    pub validator: ValAddr,
    pub entries: Vec<UnbondingEntry>,
}

impl UnbondingDelegation {
    /// Merges with an entry created in the same block for the same time.
    pub fn add_entry(&mut self, entry: UnbondingEntry) -> StdResult<()> {
        match self.entries.iter_mut().find(|e| {
            e.creation_height == entry.creation_height
                && e.completion_time == entry.completion_time
        }) {
            Some(same) => {
                same.balance = same.balance.checked_add(entry.balance)?;
                same.initial_balance =
                    same.initial_balance.checked_add(entry.balance)?;
            }
            None => self.entries.push(entry),
        }
        Ok(())
    }
}

impl Record for UnbondingDelegation {
    type Proto = pb::UnbondingDelegation;

    fn to_proto(&self) -> pb::UnbondingDelegation {
        pb::UnbondingDelegation {
            delegator_address: self.delegator.to_string(),
            validator_address: self.validator.to_string(),
            entries: self
                .entries
                .iter()
                .map(|e| pb::UnbondingDelegationEntry {
                    creation_height: e.creation_height,
                    completion_time: time_to_proto(e.completion_time),
                    initial_balance: e.initial_balance.to_string(),
                    balance: e.balance.to_string(),
                    unbonding_id: e.unbonding_id,
                    unbonding_on_hold_ref_count: 0,
                })
                .collect(),
        }
    }

    fn from_proto(u: pb::UnbondingDelegation) -> StdResult<Self> {
        Ok(Self {
            delegator: u.delegator_address.parse()?,
            validator: u.validator_address.parse()?,
            entries: u
                .entries
                .into_iter()
                .map(|e| {
                    not_held(e.unbonding_on_hold_ref_count)?;
                    Ok(UnbondingEntry {
                        creation_height: e.creation_height,
                        completion_time: time_from_proto(e.completion_time)?,
                        initial_balance: int(&e.initial_balance)?,
                        balance: int(&e.balance)?,
                        unbonding_id: e.unbonding_id,
                    })
                })
                .collect::<StdResult<_>>()?,
        })
    }
}

#[cw_serde]
pub struct RedelegationEntry {
    pub creation_height: i64,
    pub completion_time: Timestamp,
    pub initial_balance: Uint128,
    pub shares_dst: LegacyDec,
    pub unbonding_id: u64,
}

impl RedelegationEntry {
    pub fn is_mature(&self, now: Timestamp) -> bool {
        self.completion_time <= now
    }
}

#[cw_serde]
pub struct Redelegation {
    pub delegator: AccAddr,
    pub validator_src: ValAddr,
    pub validator_dst: ValAddr,
    pub entries: Vec<RedelegationEntry>,
}

impl Record for Redelegation {
    type Proto = pb::Redelegation;

    fn to_proto(&self) -> pb::Redelegation {
        pb::Redelegation {
            delegator_address: self.delegator.to_string(),
            validator_src_address: self.validator_src.to_string(),
            validator_dst_address: self.validator_dst.to_string(),
            entries: self
                .entries
                .iter()
                .map(|e| pb::RedelegationEntry {
                    creation_height: e.creation_height,
                    completion_time: time_to_proto(e.completion_time),
                    initial_balance: e.initial_balance.to_string(),
                    shares_dst: e.shares_dst.atomics(),
                    unbonding_id: e.unbonding_id,
                    unbonding_on_hold_ref_count: 0,
                })
                .collect(),
        }
    }

    fn from_proto(r: pb::Redelegation) -> StdResult<Self> {
        Ok(Self {
            delegator: r.delegator_address.parse()?,
            validator_src: r.validator_src_address.parse()?,
            validator_dst: r.validator_dst_address.parse()?,
            entries: r
                .entries
                .into_iter()
                .map(|e| {
                    not_held(e.unbonding_on_hold_ref_count)?;
                    Ok(RedelegationEntry {
                        creation_height: e.creation_height,
                        completion_time: time_from_proto(e.completion_time)?,
                        initial_balance: int(&e.initial_balance)?,
                        shares_dst: LegacyDec::from_atomics(&e.shares_dst)?,
                        unbonding_id: e.unbonding_id,
                    })
                })
                .collect::<StdResult<_>>()?,
        })
    }
}

#[cw_serde]
pub struct Params {
    /// Nanoseconds.
    pub unbonding_time: Uint64,
    pub max_validators: u32,
    pub max_entries: u32,
    /// Kept so existing queries and MsgUpdateParams round-trip. The contract
    /// stores no historical info.
    pub historical_entries: u32,
    pub bond_denom: String,
    pub min_commission_rate: LegacyDec,
}

impl Params {
    pub fn validate(&self) -> ContractResult<()> {
        let invalid = |text: &str| Err(ContractError::InvalidParams(text.into()));
        let denom = self.bond_denom.as_bytes();
        if self.unbonding_time.is_zero()
            || self.unbonding_time.u64() > i64::MAX as u64
        {
            invalid("unbonding time must be positive")
        } else if self.max_validators == 0 {
            invalid("max validators must be positive")
        } else if self.max_entries == 0 {
            invalid("max entries must be positive")
        } else if !(3..=128).contains(&denom.len())
            || !denom[0].is_ascii_alphabetic()
            || !denom
                .iter()
                .all(|b| b.is_ascii_alphanumeric() || b"/:._-".contains(b))
        {
            invalid("invalid bond denom")
        } else if self.min_commission_rate.is_negative()
            || self.min_commission_rate > LegacyDec::ONE
        {
            invalid("minimum commission rate must be between 0 and 1")
        } else {
            Ok(())
        }
    }
}

impl Record for Params {
    type Proto = pb::Params;

    fn to_proto(&self) -> pb::Params {
        let nanos = self.unbonding_time.u64();
        pb::Params {
            unbonding_time: Some(prost_types::Duration {
                seconds: (nanos / 1_000_000_000) as i64,
                nanos: (nanos % 1_000_000_000) as i32,
            }),
            max_validators: self.max_validators,
            max_entries: self.max_entries,
            historical_entries: self.historical_entries,
            bond_denom: self.bond_denom.clone(),
            min_commission_rate: self.min_commission_rate.atomics(),
        }
    }

    fn from_proto(p: pb::Params) -> StdResult<Self> {
        let time = required(p.unbonding_time)?;
        Ok(Self {
            unbonding_time: time_from_proto(Some(prost_types::Timestamp {
                seconds: time.seconds,
                nanos: time.nanos,
            }))?
            .nanos()
            .into(),
            max_validators: p.max_validators,
            max_entries: p.max_entries,
            historical_entries: p.historical_entries,
            bond_denom: p.bond_denom,
            min_commission_rate: LegacyDec::from_atomics(
                &p.min_commission_rate,
            )?,
        })
    }
}

/// A module account that holds staked coins. The contract itself holds none.
#[cw_serde]
#[derive(Copy, Eq)]
pub enum Pool {
    #[serde(rename = "bonded_tokens_pool")]
    Bonded,
    #[serde(rename = "not_bonded_tokens_pool")]
    NotBonded,
}

#[cfg(test)]
#[path = "types_test.rs"]
mod tests;
