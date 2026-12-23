use nibiru_bft_state::{Error, Result, Store};
use nibiru_bft_types::*;

macro_rules! ensure {
    ($ok:expr, $($msg:tt)+) => {
        if !$ok {
            return Err(Error::Invalid(format!($($msg)+)));
        }
    };
}
pub(crate) use ensure;

/// Whether the evidence is past both ages that the parameters allow.
pub(crate) fn is_expired(ev: &Evidence, state: &State) -> bool {
    let limits = &state.consensus_params.evidence;
    let age = state.last_block_time.unix_nanos() - ev.time().unix_nanos();
    age > limits.max_age_nanos.into()
        && state.last_block_height - ev.height() > limits.max_age_num_blocks
}

/// Checks evidence that passed [`Evidence::validate`] against this node's
/// chain: Go's `Pool.verify`. `Invalid` and `Types` errors are the fault of
/// whoever sent it.
pub(crate) fn verify(ev: &Evidence, state: &State, store: &Store) -> Result<()> {
    let height = ev.height();
    let meta = known(store.meta(height)?, "header", height)?;
    ensure!(
        ev.time() == meta.header.time,
        "evidence has another time than block {height}"
    );
    ensure!(
        !is_expired(ev, state),
        "evidence from height {height} is too old"
    );
    let validators = known(store.validators(height)?, "validators", height)?;
    match ev {
        Evidence::DuplicateVote(ev) => {
            duplicate_vote(ev, &state.chain_id, &validators)
        }
        Evidence::LightClientAttack(ev) => {
            let common = signed_header(store, height)?;
            let conflicting = &ev.conflicting_block.signed_header.header;
            let trusted = if conflicting.height == height {
                common
            } else {
                match signed_header(store, conflicting.height) {
                    Err(Error::Invalid(_)) => {
                        // An attack may claim a height that we do not have.
                        let latest = signed_header(store, store.height()?)?;
                        ensure!(
                            latest.header.time >= conflicting.time,
                            "our last block is older than the conflicting one"
                        );
                        latest
                    }
                    found => found?,
                }
            };
            light_client_attack(ev, &trusted, &validators)
        }
    }
}

fn known<T>(value: Option<T>, what: &str, height: i64) -> Result<T> {
    value.ok_or_else(|| Error::Invalid(format!("no {what} for height {height}")))
}

fn signed_header(store: &Store, height: i64) -> Result<SignedHeader> {
    Ok(SignedHeader {
        header: known(store.meta(height)?, "header", height)?.header,
        commit: known(store.commit(height)?, "commit", height)?,
    })
}

fn duplicate_vote(
    ev: &DuplicateVoteEvidence,
    chain_id: &str,
    validators: &ValidatorSet,
) -> Result<()> {
    let (a, b) = (&ev.vote_a, &ev.vote_b);
    let Some((_, val)) = validators.get_by_address(&a.validator_address) else {
        return Err(Error::Invalid("the voter was not a validator".into()));
    };
    ensure!(
        (a.height, a.round, a.vote_type) == (b.height, b.round, b.vote_type),
        "the votes are for different steps"
    );
    ensure!(
        a.validator_address == b.validator_address,
        "the votes are by different validators"
    );
    ensure!(a.block_id != b.block_id, "the votes are for the same block");
    ensure!(
        a.validator_address == val.pub_key.address()[..],
        "the validator's address is not that of its key"
    );
    ensure!(
        ev.validator_power == val.voting_power,
        "evidence gives the validator power {}, not {}",
        ev.validator_power,
        val.voting_power
    );
    total_power(ev.total_voting_power, validators)?;
    for vote in [a, b] {
        ensure!(
            val.pub_key
                .verify(&vote.sign_bytes(chain_id), &vote.signature),
            "wrong signature on a vote"
        );
    }
    Ok(())
}

fn total_power(claimed: i64, validators: &ValidatorSet) -> Result<()> {
    let total = validators.total_voting_power();
    ensure!(
        claimed == total,
        "evidence gives total power {claimed}, not {total}"
    );
    Ok(())
}

/// `trusted` is our header at the conflicting height, or our last one.
/// `validators` are those of the common height.
fn light_client_attack(
    ev: &LightClientAttackEvidence,
    trusted: &SignedHeader,
    validators: &ValidatorSet,
) -> Result<()> {
    let SignedHeader { header, commit } = &ev.conflicting_block.signed_header;
    let chain_id = &trusted.header.chain_id;
    if ev.common_height != header.height {
        // One step of a light client: 1/3 of the validators it trusted signed.
        let third = Fraction {
            numerator: 1,
            denominator: 3,
        };
        validators
            .verify_commit_light_trusting(chain_id, commit, third, true)?;
    } else {
        ensure!(
            !is_lunatic(header, &trusted.header),
            "a conflicting block at the common height must follow from the state"
        );
    }
    ev.conflicting_block.validator_set.verify_commit_light(
        chain_id,
        &commit.block_id,
        header.height,
        commit,
        true,
    )?;
    total_power(ev.total_voting_power, validators)?;
    if header.height > trusted.header.height {
        ensure!(
            header.time <= trusted.header.time,
            "the conflicting block is newer than our last one"
        );
    }
    ensure!(
        header.hash() != trusted.header.hash(),
        "the conflicting block is our own"
    );

    let guilty = byzantine_validators(ev, trusted, validators)?;
    // Evidence that names nobody has no use for the application.
    ensure!(!guilty.is_empty(), "evidence does not show who is guilty");
    ensure!(
        guilty.len() == ev.byzantine_validators.len(),
        "evidence names {} validators, not {}",
        ev.byzantine_validators.len(),
        guilty.len()
    );
    for (val, named) in guilty.iter().zip(&ev.byzantine_validators) {
        ensure!(
            (&named.address, named.voting_power)
                == (&val.address, val.voting_power),
            "evidence names another validator or power"
        );
        // The application is told the address of the key.
        ensure!(
            named.address == named.pub_key.address()[..],
            "a named validator has the address of another key"
        );
    }
    Ok(())
}

/// Whether a header has fields that cannot follow from the state.
fn is_lunatic(header: &Header, trusted: &Header) -> bool {
    let derived = |h: &Header| {
        [
            h.validators_hash.clone(),
            h.next_validators_hash.clone(),
            h.consensus_hash.clone(),
            h.app_hash.clone(),
            h.last_results_hash.clone(),
        ]
    };
    derived(header) != derived(trusted)
}

/// Those who provably broke the rules, by falling power and then by address.
fn byzantine_validators(
    ev: &LightClientAttackEvidence,
    trusted: &SignedHeader,
    common: &ValidatorSet,
) -> Result<Vec<Validator>> {
    let conflicting = &ev.conflicting_block.signed_header;
    let signed = |sig: &&CommitSig| sig.flag == BlockIdFlag::Commit;
    let mut guilty = Vec::new();
    if is_lunatic(&conflicting.header, &trusted.header) {
        // Whoever signed a made-up header.
        for sig in conflicting.commit.signatures.iter().filter(signed) {
            if let Some((_, val)) = common.get_by_address(&sig.validator_address)
            {
                guilty.push(val.clone());
            }
        }
    } else if conflicting.commit.round == trusted.commit.round {
        // Whoever signed both blocks. The validators are the same, in order.
        let pairs = conflicting
            .commit
            .signatures
            .iter()
            .zip(&trusted.commit.signatures);
        for (sig, _) in pairs.filter(|(a, b)| signed(a) && signed(b)) {
            let val = ev
                .conflicting_block
                .validator_set
                .get_by_address(&sig.validator_address);
            let Some((_, val)) = val else {
                return Err(Error::Invalid(
                    "a signer is not a validator".into(),
                ));
            };
            guilty.push(val.clone());
        }
    }
    guilty.sort_by(|a, b| {
        b.voting_power
            .cmp(&a.voting_power)
            .then_with(|| a.address.cmp(&b.address))
    });
    Ok(guilty)
}

#[cfg(test)]
#[path = "verify_test.rs"]
mod tests;
