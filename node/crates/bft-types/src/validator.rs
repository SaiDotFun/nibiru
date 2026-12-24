use std::cmp::Ordering;

use bytes::Bytes;
use nibiru_bft_proto::{abci, crypto, types as pb, Message};

use crate::error::{ensure, required, Error, Result};
use crate::evidence::push_varint;
use crate::{merkle, Address, Hash, PublicKey};

/// Keeps the priority arithmetic below from overflowing.
pub const MAX_TOTAL_VOTING_POWER: i64 = i64::MAX / 8;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Validator {
    pub address: Address,
    pub pub_key: PublicKey,
    pub voting_power: i64,
    pub proposer_priority: i64,
}

impl Validator {
    pub fn new(pub_key: PublicKey, voting_power: i64) -> Self {
        Self {
            address: Bytes::copy_from_slice(&pub_key.address()),
            pub_key,
            voting_power,
            proposer_priority: 0,
        }
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(
            self.voting_power >= 0,
            "validator has negative voting power"
        );
        ensure!(
            self.address == self.pub_key.address()[..],
            "address is not the public key's"
        );
        Ok(())
    }

    /// `Less` if `self` proposes before `other`.
    fn cmp_priority(&self, other: &Self) -> Ordering {
        other
            .proposer_priority
            .cmp(&self.proposer_priority)
            .then_with(|| self.address.cmp(&other.address))
    }
}

fn public_key(key: Option<crypto::PublicKey>) -> Result<PublicKey> {
    use crypto::public_key::Sum;
    let key = key.unwrap_or_default();
    // Nibiru's consensus parameters allow only ed25519.
    let other = match &key.sum {
        Some(Sum::Secp256k1(_)) => Some("secp256k1"),
        Some(Sum::Mldsa65(_)) => Some("ml_dsa_65"),
        Some(Sum::Ed25519(_)) | None => None,
    };
    if let Some(kind) = other {
        return Err(Error::Invalid(format!(
            "validator key type {kind} is not supported"
        )));
    }
    PublicKey::try_from(key).map_err(|e| Error::Invalid(e.to_string()))
}

impl TryFrom<pb::Validator> for Validator {
    type Error = Error;
    /// [`Validator::validate`] checks the address.
    fn try_from(v: pb::Validator) -> Result<Self> {
        Ok(Self {
            address: v.address,
            pub_key: public_key(v.pub_key)?,
            voting_power: v.voting_power,
            proposer_priority: v.proposer_priority,
        })
    }
}

impl From<&Validator> for pb::Validator {
    fn from(v: &Validator) -> Self {
        Self {
            address: v.address.clone(),
            pub_key: Some((&v.pub_key).into()),
            voting_power: v.voting_power,
            proposer_priority: v.proposer_priority,
        }
    }
}

/// A change that the application returned from `FinalizeBlock`.
impl TryFrom<abci::ValidatorUpdate> for Validator {
    type Error = Error;
    fn try_from(u: abci::ValidatorUpdate) -> Result<Self> {
        Ok(Self::new(public_key(u.pub_key)?, u.power))
    }
}

/// The validators at one height, by falling power and then rising address.
/// The proposer rotates with [`Self::increment_proposer_priority`].
#[derive(Debug, Default)]
pub struct ValidatorSet {
    validators: Vec<Validator>,
    proposer: Option<Validator>,
    /// Whether changes to that member's priority also show in `proposer`. They
    /// do until the set is copied.
    proposer_is_member: bool,
    total_voting_power: i64,
}

impl Clone for ValidatorSet {
    fn clone(&self) -> Self {
        Self {
            validators: self.validators.clone(),
            proposer: self.proposer.clone(),
            proposer_is_member: false,
            total_voting_power: self.total_voting_power,
        }
    }
}

impl PartialEq for ValidatorSet {
    fn eq(&self, other: &Self) -> bool {
        self.validators == other.validators && self.proposer == other.proposer
    }
}

impl Eq for ValidatorSet {}

impl ValidatorSet {
    /// Fails on duplicates, on power that is not positive, and on too much
    /// total power. An empty list gives an empty set.
    pub fn new(validators: Vec<Validator>) -> Result<Self> {
        let mut set = Self::default();
        if !validators.is_empty() {
            set.apply_changes(validators, false)?;
            set.increment_proposer_priority(1);
        }
        Ok(set)
    }

    /// Rebuilds a set from validators that already have priorities, such as an
    /// RPC response.
    pub fn from_existing(mut validators: Vec<Validator>) -> Result<Self> {
        ensure!(!validators.is_empty(), "validator set is empty");
        validators.iter().try_for_each(Validator::validate)?;
        let total_voting_power = total_power(&validators)?;
        // The previous proposer now has the lowest priority.
        let proposer =
            validators.iter().max_by(|a, b| a.cmp_priority(b)).cloned();
        sort_by_power(&mut validators);
        Ok(Self {
            validators,
            proposer,
            proposer_is_member: true,
            total_voting_power,
        })
    }

    pub fn validators(&self) -> &[Validator] {
        &self.validators
    }

    pub fn len(&self) -> usize {
        self.validators.len()
    }

    pub fn is_empty(&self) -> bool {
        self.validators.is_empty()
    }

    pub fn total_voting_power(&self) -> i64 {
        self.total_voting_power
    }

    pub fn get(&self, index: i32) -> Option<&Validator> {
        self.validators.get(usize::try_from(index).ok()?)
    }

    pub fn get_by_address(&self, address: &[u8]) -> Option<(usize, &Validator)> {
        self.validators
            .iter()
            .enumerate()
            .find(|(_, v)| v.address == address)
    }

    /// `None` only for an empty set.
    pub fn proposer(&self) -> Option<&Validator> {
        self.proposer
            .as_ref()
            .or_else(|| self.validators.iter().min_by(|a, b| a.cmp_priority(b)))
    }

    /// The Merkle root of keys and powers, without priorities.
    pub fn hash(&self) -> Hash {
        let leaves: Vec<_> = self
            .validators
            .iter()
            .map(|v| {
                pb::SimpleValidator {
                    pub_key: Some((&v.pub_key).into()),
                    voting_power: v.voting_power,
                }
                .encode_to_vec()
            })
            .collect();
        Bytes::copy_from_slice(&merkle::root(&leaves))
    }

    /// Detects peers whose proposer rotation differs. Empty for an empty set.
    pub fn proposer_priority_hash(&self) -> Hash {
        if self.is_empty() {
            return Hash::new();
        }
        let mut data = Vec::new();
        for v in &self.validators {
            push_varint(&mut data, v.proposer_priority);
        }
        Bytes::copy_from_slice(&merkle::sha256(&data))
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(!self.is_empty(), "validator set is empty");
        for (i, v) in self.validators.iter().enumerate() {
            v.validate()
                .map_err(|e| e.within(format!("validator {i}")))?;
        }
        let proposer = required(self.proposer.as_ref(), "proposer")?;
        proposer.validate()?;
        ensure!(
            self.get_by_address(&proposer.address).is_some(),
            "proposer is not a validator"
        );
        Ok(())
    }

    /// Moves the proposer on by `times` rounds. Panics if the set is empty or
    /// `times` is zero, which are bugs in the caller.
    pub fn increment_proposer_priority(&mut self, times: u32) {
        assert!(!self.is_empty() && times > 0, "nothing to rotate");
        self.rescale_priorities();
        let mut proposer = 0;
        for _ in 0..times {
            for v in &mut self.validators {
                v.proposer_priority =
                    v.proposer_priority.saturating_add(v.voting_power);
            }
            proposer = (0..self.len())
                .min_by(|&a, &b| {
                    self.validators[a].cmp_priority(&self.validators[b])
                })
                .expect("set is not empty");
            let v = &mut self.validators[proposer];
            v.proposer_priority =
                v.proposer_priority.saturating_sub(self.total_voting_power);
        }
        self.proposer = Some(self.validators[proposer].clone());
        self.proposer_is_member = true;
    }

    /// Limits the spread of priorities to twice the total power, then centers
    /// them on zero.
    fn rescale_priorities(&mut self) {
        let priorities = || self.validators.iter().map(|v| v.proposer_priority);
        let (Some(min), Some(max)) = (priorities().min(), priorities().max())
        else {
            return;
        };
        // Wraps, so that every i64 is a valid priority.
        let diff = max.wrapping_sub(min).wrapping_abs();
        let window = 2 * self.total_voting_power;
        if window > 0 && diff > window {
            let ratio = diff.wrapping_add(window - 1) / window;
            for v in &mut self.validators {
                v.proposer_priority /= ratio;
            }
        }
        let sum: i128 = self
            .validators
            .iter()
            .map(|v| i128::from(v.proposer_priority))
            .sum();
        // Rounds down. An average of i64s fits in an i64.
        let average = sum.div_euclid(self.len() as i128) as i64;
        for v in &mut self.validators {
            v.proposer_priority = v.proposer_priority.saturating_sub(average);
        }
    }

    /// Applies the application's changes; power 0 removes a validator. The set
    /// does not change on error. The caller then rotates the proposer.
    pub fn update(&mut self, changes: Vec<Validator>) -> Result<()> {
        if changes.is_empty() {
            return Ok(());
        }
        self.apply_changes(changes, true)
    }

    fn apply_changes(
        &mut self,
        mut changes: Vec<Validator>,
        allow_removals: bool,
    ) -> Result<()> {
        changes.sort_by(|a, b| a.address.cmp(&b.address));
        for pair in changes.windows(2) {
            ensure!(
                pair[0].address != pair[1].address,
                "duplicate validator change"
            );
        }
        for v in &changes {
            ensure!(
                (0..=MAX_TOTAL_VOTING_POWER).contains(&v.voting_power),
                "voting power {} is out of range",
                v.voting_power
            );
        }
        let (mut updates, removals): (Vec<_>, Vec<_>) =
            changes.into_iter().partition(|v| v.voting_power > 0);
        ensure!(
            allow_removals || removals.is_empty(),
            "validator has voting power 0"
        );

        let mut removed_power = 0;
        for v in &removals {
            let (_, old) = self.get_by_address(&v.address).ok_or_else(|| {
                Error::Invalid("removed validator is not in the set".into())
            })?;
            removed_power += old.voting_power;
        }
        let old_power = |v: &Validator| {
            self.get_by_address(&v.address).map(|(_, v)| v.voting_power)
        };
        ensure!(
            updates.iter().any(|v| old_power(v).is_none())
                || self.len() > removals.len(),
            "changes would leave no validators"
        );

        // Decreases first, so the limit applies to the final total only.
        let mut deltas: Vec<i64> = updates
            .iter()
            .map(|v| v.voting_power - old_power(v).unwrap_or(0))
            .collect();
        deltas.sort_unstable();
        let mut total = self.total_voting_power - removed_power;
        for delta in deltas {
            total += delta;
            ensure!(
                total <= MAX_TOTAL_VOTING_POWER,
                "total voting power exceeds {MAX_TOTAL_VOTING_POWER}"
            );
        }

        // A new validator starts behind the others, so that leaving and coming
        // back does not reset a low priority.
        let before_removals = total + removed_power;
        for v in &mut updates {
            v.proposer_priority = match self.get_by_address(&v.address) {
                Some((_, old)) => old.proposer_priority,
                None => -(before_removals + (before_removals >> 3)),
            };
        }

        let changed = |v: &Validator| {
            let same = |c: &Validator| c.address == v.address;
            updates.iter().any(same) || removals.iter().any(same)
        };
        if self.proposer.as_ref().is_some_and(changed) {
            self.proposer_is_member = false;
        }
        self.validators.retain(|v| !changed(v));
        self.validators.append(&mut updates);
        self.total_voting_power = total;
        self.rescale_priorities();
        sort_by_power(&mut self.validators);
        if self.proposer_is_member {
            let proposer = self
                .proposer
                .as_ref()
                .and_then(|p| self.get_by_address(&p.address));
            self.proposer = proposer.map(|(_, v)| v.clone());
        }
        Ok(())
    }
}

fn sort_by_power(validators: &mut [Validator]) {
    validators.sort_by(|a, b| {
        b.voting_power
            .cmp(&a.voting_power)
            .then_with(|| a.address.cmp(&b.address))
    });
}

fn total_power(validators: &[Validator]) -> Result<i64> {
    validators.iter().try_fold(0i64, |sum, v| {
        let sum = sum.saturating_add(v.voting_power);
        ensure!(
            sum <= MAX_TOTAL_VOTING_POWER,
            "total voting power exceeds {MAX_TOTAL_VOTING_POWER}"
        );
        Ok(sum)
    })
}

impl TryFrom<pb::ValidatorSet> for ValidatorSet {
    type Error = Error;
    fn try_from(set: pb::ValidatorSet) -> Result<Self> {
        let validators: Vec<Validator> = set
            .validators
            .into_iter()
            .map(TryInto::try_into)
            .collect::<Result<_>>()?;
        // The sender's total is not trusted, so it is not read.
        let total_voting_power = total_power(&validators)?;
        let set = Self {
            validators,
            proposer: Some(required(set.proposer, "proposer")?.try_into()?),
            proposer_is_member: false,
            total_voting_power,
        };
        set.validate()?;
        Ok(set)
    }
}

impl From<&ValidatorSet> for pb::ValidatorSet {
    fn from(set: &ValidatorSet) -> Self {
        Self {
            validators: set.validators.iter().map(Into::into).collect(),
            proposer: set.proposer().map(Into::into),
            // Not sent. The receiver adds it up.
            total_voting_power: 0,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::ConsensusParams;
    use crypto::public_key::Sum;
    use nibiru_bft_proto::types::{ConsensusParams as Update, ValidatorParams};

    #[test]
    fn names_the_key_type_it_does_not_support() {
        for (kind, sum) in [
            ("secp256k1", Sum::Secp256k1(vec![2; 33].into())),
            ("ml_dsa_65", Sum::Mldsa65(vec![1; 1952].into())),
        ] {
            let want = format!("validator key type {kind} is not supported");
            let validator = pb::Validator {
                pub_key: Some(crypto::PublicKey { sum: Some(sum) }),
                ..Default::default()
            };
            let err = Validator::try_from(validator).unwrap_err();
            assert!(err.to_string().contains(&want), "{err}");

            // A change of the parameters that allows this type.
            let update = Update {
                validator: Some(ValidatorParams {
                    pub_key_types: vec!["ed25519".into(), kind.into()],
                }),
                ..Default::default()
            };
            let params = ConsensusParams::default().updated(&update).unwrap();
            let err = params.validate().unwrap_err();
            assert!(err.to_string().contains(&want), "{err}");
        }
    }
}
