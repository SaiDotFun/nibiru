use std::collections::HashMap;

use ed25519_consensus::{batch, Signature, VerificationKeyBytes};

use crate::error::{ensure, Error, Result};
use crate::{BlockId, BlockIdFlag, Commit, ExtendedCommit, ValidatorSet};

/// The share of trusted voting power that must sign a header.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Fraction {
    pub numerator: i64,
    pub denominator: i64,
}

impl ValidatorSet {
    /// Checks that more than 2/3 signed `commit` for this block, and that every
    /// signature in it is valid, including those for nil.
    pub fn verify_commit(
        &self,
        chain_id: &str,
        block_id: &BlockId,
        height: i64,
        commit: &Commit,
    ) -> Result<()> {
        self.check_commit(block_id, height, commit)?;
        Check {
            check_nil: true,
            check_all: true,
            by_index: true,
            needed: self.two_thirds(),
        }
        .run(self, chain_id, commit)
    }

    /// Checks that more than 2/3 signed, ignoring votes for nil. Unless
    /// `check_all`, stops at the first signature that passes 2/3.
    pub fn verify_commit_light(
        &self,
        chain_id: &str,
        block_id: &BlockId,
        height: i64,
        commit: &Commit,
        check_all: bool,
    ) -> Result<()> {
        self.check_commit(block_id, height, commit)?;
        Check {
            check_nil: false,
            check_all,
            by_index: true,
            needed: self.two_thirds(),
        }
        .run(self, chain_id, commit)
    }

    /// Checks that more than `trust` of this set signed `commit`, which may
    /// come from a later validator set.
    pub fn verify_commit_light_trusting(
        &self,
        chain_id: &str,
        commit: &Commit,
        trust: Fraction,
        check_all: bool,
    ) -> Result<()> {
        ensure!(
            trust.numerator >= 0 && trust.denominator > 0,
            "invalid trust level"
        );
        let needed = self
            .total_voting_power()
            .checked_mul(trust.numerator)
            .ok_or_else(|| {
                Error::Invalid("trust level numerator is too large".into())
            })?
            / trust.denominator;
        Check {
            check_nil: false,
            check_all,
            by_index: false,
            needed,
        }
        .run(self, chain_id, commit)
    }

    /// [`Self::verify_commit`], and every vote extension's signature.
    pub fn verify_extended_commit(
        &self,
        chain_id: &str,
        block_id: &BlockId,
        height: i64,
        commit: &ExtendedCommit,
    ) -> Result<()> {
        commit.ensure_extensions(true)?;
        self.verify_commit(chain_id, block_id, height, &commit.to_commit())?;
        for (i, val) in self.validators().iter().enumerate() {
            if let Some(vote) = commit.vote(i) {
                vote.verify_extension(chain_id, &val.pub_key)?;
            }
        }
        Ok(())
    }

    fn two_thirds(&self) -> i64 {
        self.total_voting_power() * 2 / 3
    }

    fn check_commit(
        &self,
        block_id: &BlockId,
        height: i64,
        commit: &Commit,
    ) -> Result<()> {
        let signatures = commit.signatures.len();
        ensure!(
            signatures == self.len(),
            "{signatures} signatures, {} validators",
            self.len()
        );
        ensure!(
            height == commit.height,
            "commit is for height {}, not {height}",
            commit.height
        );
        ensure!(*block_id == commit.block_id, "commit is for another block");
        Ok(())
    }
}

struct Check {
    check_nil: bool,
    check_all: bool,
    /// Signature `i` is by validator `i`. Otherwise look signers up by address
    /// and skip the unknown ones.
    by_index: bool,
    needed: i64,
}

impl Check {
    /// Counts the power, then verifies the signatures as a batch.
    fn run(
        &self,
        vals: &ValidatorSet,
        chain_id: &str,
        commit: &Commit,
    ) -> Result<()> {
        let mut power = 0;
        let mut seen = HashMap::new();
        let mut items = Vec::new();
        for (i, sig) in commit.signatures.iter().enumerate() {
            let counts = sig.flag == BlockIdFlag::Commit;
            if !counts && !(self.check_nil && sig.flag == BlockIdFlag::Nil) {
                continue;
            }
            let val = if self.by_index {
                let val = &vals.validators()[i];
                ensure!(
                    val.address == sig.validator_address,
                    "signature {i}: wrong address"
                );
                val
            } else {
                let Some((v, val)) = vals.get_by_address(&sig.validator_address)
                else {
                    continue;
                };
                if let Some(first) = seen.insert(v, i) {
                    return Err(Error::Invalid(format!(
                        "double vote at {first} and {i}"
                    )));
                }
                val
            };
            let signature =
                Signature::try_from(&sig.signature[..]).map_err(|_| {
                    Error::Invalid(format!("signature {i} is not 64 bytes"))
                })?;
            let vote = commit.vote(i).expect("signature is not absent");
            let key = VerificationKeyBytes::from(val.pub_key.0);
            let msg = vote.sign_bytes(chain_id);
            // A single signature is verified before it counts.
            if commit.signatures.len() == 1 {
                ensure!(
                    val.pub_key.verify(&msg, &sig.signature),
                    "wrong signature {i}"
                );
            }
            items.push((i, batch::Item::from((key, signature, &msg))));
            if counts {
                power += val.voting_power;
            }
            if !self.check_all && power > self.needed {
                break;
            }
        }
        if power <= self.needed {
            return Err(Error::NotEnoughVotingPower {
                got: power,
                needed: self.needed,
            });
        }
        let mut batch = batch::Verifier::new();
        for (_, item) in &items {
            batch.queue(item.clone());
        }
        if batch.verify(rand::thread_rng()).is_ok() {
            return Ok(());
        }
        for (i, item) in items {
            ensure!(item.verify_single().is_ok(), "wrong signature {i}");
        }
        Err(Error::Invalid("batch verification failed".into()))
    }
}
