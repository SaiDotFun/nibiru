use std::time::Duration;

use nibiru_bft_types::{Error, Fraction, LightBlock, Time};

/// At least one honest validator is in every third of the voting power.
pub const DEFAULT_TRUST_LEVEL: Fraction = Fraction {
    numerator: 1,
    denominator: 3,
};

#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
pub enum VerifyError {
    #[error("the trusted header has expired")]
    Expired,
    /// Not a fault. A header in between can close the gap.
    #[error(
        "too few trusted validators signed: {got}, needed more than {needed}"
    )]
    Untrusted { got: i64, needed: i64 },
    #[error("invalid header: {0}")]
    Invalid(String),
}

impl From<Error> for VerifyError {
    fn from(err: Error) -> Self {
        Self::Invalid(err.to_string())
    }
}

/// Checks `new` against the older `trusted`: `Verify` in Go. Checks the
/// contents of `new` too, so it can come straight from a peer.
pub fn verify(
    trusted: &LightBlock,
    new: &LightBlock,
    trusting_period: Duration,
    trust_level: Fraction,
    max_clock_drift: Duration,
    now: Time,
) -> Result<(), VerifyError> {
    let (old, header) =
        (&trusted.signed_header.header, &new.signed_header.header);
    let commit = &new.signed_header.commit;
    let invalid = |reason: &str| Err(VerifyError::Invalid(reason.into()));

    let Ok(chain_id) = std::str::from_utf8(&old.chain_id) else {
        return invalid("chain ID is not text");
    };
    if expired(trusted, trusting_period, now) {
        return Err(VerifyError::Expired);
    }
    new.validate(chain_id)?;
    if header.height <= old.height {
        return invalid("its height is not above the trusted one");
    }
    if header.time <= old.time {
        return invalid("its time is not after the trusted one");
    }
    if header.time.unix_nanos() >= now.unix_nanos() + nanos(max_clock_drift) {
        return invalid("its time is in the future");
    }
    if header.height == old.height + 1 {
        if header.validators_hash != old.next_validators_hash {
            return invalid("the trusted header announced other validators");
        }
    } else {
        trusted
            .validator_set
            .verify_commit_light_trusting(chain_id, commit, trust_level, false)
            .map_err(|err| match err {
                Error::NotEnoughVotingPower { got, needed } => {
                    VerifyError::Untrusted { got, needed }
                }
                err => err.into(),
            })?;
    }
    // Last, because a peer chooses how large the new set is.
    new.validator_set.verify_commit_light(
        chain_id,
        &commit.block_id,
        header.height,
        commit,
        false,
    )?;
    Ok(())
}

pub(crate) fn expired(block: &LightBlock, period: Duration, now: Time) -> bool {
    let time = block.signed_header.header.time;
    time.unix_nanos() + nanos(period) <= now.unix_nanos()
}

fn nanos(duration: Duration) -> i128 {
    // The longest `Duration` has fewer than 2^94 nanoseconds.
    duration.as_nanos() as i128
}

#[cfg(test)]
#[path = "verify_test.rs"]
mod tests;
