use std::collections::BTreeMap;
use std::time::Duration;

use nibiru_bft_types::{
    Commit, ConsensusParams, Fraction, Hash, Header, LightBlock, State, Time,
};

use crate::verify::expired;
use crate::{verify, Provider, ProviderError, VerifyError, DEFAULT_TRUST_LEVEL};

/// Verified blocks to remember.
const REMEMBER: usize = 1000;

#[derive(Clone, Debug)]
pub struct Options {
    /// How long to trust a header. Keep it well below the unbonding period,
    /// after which its validators have nothing left to lose.
    pub trusting_period: Duration,
    /// The share of trusted power that must sign a later header, from 1/3 to 1.
    pub trust_level: Fraction,
    pub max_clock_drift: Duration,
    /// How far a witness may be behind.
    pub max_block_lag: Duration,
}

impl Options {
    /// Go's defaults.
    pub fn new(trusting_period: Duration) -> Self {
        Self {
            trusting_period,
            trust_level: DEFAULT_TRUST_LEVEL,
            max_clock_drift: Duration::from_secs(10),
            max_block_lag: Duration::from_secs(10),
        }
    }
}

/// The header to start from. The operator gets it from someone they trust.
#[derive(Clone, Debug)]
pub struct Trust {
    pub height: i64,
    pub hash: Hash,
}

#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error("light client setup: {0}")]
    Setup(String),
    #[error(transparent)]
    Provider(#[from] ProviderError),
    #[error("cannot verify block {to} from {from}: {reason}")]
    Verify {
        from: i64,
        to: i64,
        reason: VerifyError,
    },
    /// Two nodes proved different blocks. Someone attacks the chain, or us.
    #[error("{witness} has another valid chain at height {height}")]
    Attack { witness: String, height: i64 },
    #[error("{0} disagrees about the block at height {1}")]
    Disagreement(String, i64),
    #[error("no other node confirmed block {0}")]
    Unconfirmed(i64),
    #[error("no other node left to compare with")]
    NoWitnesses,
    #[error("{0}")]
    Invalid(String),
}

pub struct Client {
    chain_id: String,
    options: Options,
    primary: Box<dyn Provider>,
    witnesses: Vec<Box<dyn Provider>>,
    /// Never empty.
    trusted: BTreeMap<i64, LightBlock>,
}

/// What a witness says about a block of the primary.
enum Answer {
    Same,
    Nothing(ProviderError),
    Bad(ProviderError),
    Conflict(LightBlock),
    OtherPriorities,
}

impl Client {
    /// Fetches the trusted block. The first provider is the primary, which
    /// supplies the blocks. The others are witnesses, which confirm them.
    pub fn new(
        chain_id: &str,
        options: Options,
        trust: Trust,
        mut providers: Vec<Box<dyn Provider>>,
    ) -> Result<Self, Error> {
        let setup = |reason: &str| Err(Error::Setup(reason.into()));
        let Fraction {
            numerator,
            denominator,
        } = options.trust_level;
        if denominator <= 0
            || numerator > denominator
            || numerator.saturating_mul(3) < denominator
        {
            return setup("the trust level must be from 1/3 to 1");
        }
        if options.trusting_period.is_zero() {
            return setup("the trusting period is zero");
        }
        if trust.height <= 0 || trust.hash.len() != 32 {
            return setup("trusted height or hash is not valid");
        }
        if providers.len() < 2 {
            return setup("at least two nodes are needed");
        }
        let witnesses = providers.split_off(1);
        let mut client = Self {
            chain_id: chain_id.into(),
            options,
            primary: providers.remove(0),
            witnesses,
            trusted: BTreeMap::new(),
        };

        let block = client.fetch(trust.height)?;
        check_block(chain_id, &block, Some(trust.height))?;
        if hash(&block) != trust.hash {
            return setup("the node has another block at the trusted height");
        }
        client.check_commit(&block)?;
        let mut bad = vec![];
        for i in 0..client.witnesses.len() {
            match client.compare(i, &block) {
                Answer::Same => {}
                Answer::Nothing(err) => client.log(i, &err),
                Answer::Bad(err) => {
                    client.log(i, &err);
                    bad.push(i);
                }
                Answer::Conflict(_) | Answer::OtherPriorities => {
                    let name = client.witnesses[i].name().into();
                    return Err(Error::Disagreement(name, trust.height));
                }
            }
        }
        client.drop_witnesses(bad)?;
        client.trusted.insert(trust.height, block);
        Ok(client)
    }

    pub fn chain_id(&self) -> &str {
        &self.chain_id
    }

    /// The verified block at `height`. `now` is the current time.
    pub fn block(
        &mut self,
        height: i64,
        now: Time,
    ) -> Result<LightBlock, Error> {
        if let Some(block) = self.trusted.get(&height) {
            return Ok(block.clone());
        }
        if height <= 0 {
            return Err(Error::Invalid(format!("no block {height}")));
        }
        let before = self.trusted.range(..height).next_back();
        let block = match before.map(|(_, block)| block.clone()) {
            Some(trusted) => self.forwards(&trusted, height, now)?,
            None => self.backwards(height, now)?,
        };
        self.trusted.insert(height, block.clone());
        if self.trusted.len() > REMEMBER {
            self.trusted.pop_first();
        }
        Ok(block)
    }

    /// The parameters for the block at `height`. The header proves only the
    /// block limits among them.
    pub fn consensus_params(
        &mut self,
        height: i64,
        now: Time,
    ) -> Result<ConsensusParams, Error> {
        let block = self.block(height, now)?;
        let params = self.primary.consensus_params(height)?;
        let bad = |reason: String| ProviderError::Bad(reason);
        params.validate().map_err(|err| bad(err.to_string()))?;
        if params.hash() != block.signed_header.header.consensus_hash {
            return Err(bad("parameters are not the header's".into()).into());
        }
        Ok(params)
    }

    /// What a node needs to go on from a snapshot of `height`: the state after
    /// that block, and the commit for it. `state.app_hash` is the hash that the
    /// restored application must have. Fails until the chain has two more
    /// blocks, which name the next validators.
    pub fn state(
        &mut self,
        height: i64,
        initial_height: i64,
        now: Time,
    ) -> Result<(State, Commit), Error> {
        let last = self.block(height, now)?;
        let current = self.block(height + 1, now)?;
        let next = self.block(height + 2, now)?;
        let consensus_params = self.consensus_params(height + 1, now)?;
        let commit = last.signed_header.commit;
        // All of it, because the node will build on it and serve it.
        last.validator_set
            .verify_commit(&self.chain_id, &commit.block_id, height, &commit)
            .map_err(|err| ProviderError::Bad(err.to_string()))?;
        let header = current.signed_header.header;
        let state = State {
            version: header.version,
            software: env!("CARGO_PKG_VERSION").into(),
            chain_id: self.chain_id.clone(),
            initial_height,
            last_block_height: height,
            last_block_id: commit.block_id.clone(),
            last_block_time: last.signed_header.header.time,
            next_validators: next.validator_set,
            validators: current.validator_set,
            last_validators: last.validator_set,
            last_height_validators_changed: height + 2,
            consensus_params,
            last_height_consensus_params_changed: height + 1,
            last_results_hash: header.last_results_hash,
            app_hash: header.app_hash,
            // The restored application tells.
            next_block_commit_wait_millis: None,
        };
        Ok((state, commit))
    }

    fn forwards(
        &mut self,
        trusted: &LightBlock,
        height: i64,
        now: Time,
    ) -> Result<LightBlock, Error> {
        let target = self.fetch(height)?;
        loop {
            let result = self.bisect(&*self.primary, trusted, &target, now);
            let Err(err) = result else { break };
            let between = match &err {
                Error::Verify {
                    to,
                    reason: VerifyError::Invalid(_),
                    ..
                } => *to != height,
                Error::Provider(ProviderError::Bad(_)) => true,
                _ => false,
            };
            // If only a block in between was wrong, go on with another node
            // that has the same target.
            if !between {
                return Err(err);
            }
            match self.replace_primary(height, true) {
                Ok(other) if hash(&other) == hash(&target) => {}
                _ => return Err(err),
            }
        }
        self.confirm(trusted, &target, now)?;
        Ok(target)
    }

    /// Verifies `target`, through blocks in between if needed.
    fn bisect(
        &self,
        source: &dyn Provider,
        trusted: &LightBlock,
        target: &LightBlock,
        now: Time,
    ) -> Result<(), Error> {
        let mut verified = trusted.clone();
        // From the target down, each closer to the verified block.
        let mut pending = vec![target.clone()];
        let mut depth = 0;
        loop {
            let from = height(&verified);
            let to = height(&pending[depth]);
            let result = verify(
                &verified,
                &pending[depth],
                self.options.trusting_period,
                self.options.trust_level,
                self.options.max_clock_drift,
                now,
            );
            match result {
                Ok(()) if depth == 0 => return Ok(()),
                Ok(()) => {
                    verified = pending.swap_remove(depth);
                    pending.truncate(depth);
                    depth = 0;
                }
                Err(VerifyError::Untrusted { .. }) => {
                    depth += 1;
                    if depth == pending.len() {
                        // Go's share. Half would soon meet its own steps again.
                        let pivot = from + (to - from) * 9 / 16;
                        let block = source.light_block(Some(pivot))?;
                        check_block(&self.chain_id, &block, Some(pivot))?;
                        pending.push(block);
                    }
                }
                Err(reason) => return Err(Error::Verify { from, to, reason }),
            }
        }
    }

    /// Follows the hash links down from the oldest trusted block.
    fn backwards(
        &mut self,
        target: i64,
        now: Time,
    ) -> Result<LightBlock, Error> {
        let Some((_, oldest)) = self.trusted.first_key_value() else {
            return Err(Error::Invalid("no trusted block".into()));
        };
        if expired(oldest, self.options.trusting_period, now) {
            return Err(Error::Verify {
                from: height(oldest),
                to: target,
                reason: VerifyError::Expired,
            });
        }
        let mut next = oldest.signed_header.header.clone();
        loop {
            let wanted = next.height - 1;
            let mut block = self.fetch(wanted)?;
            while !precedes(&block.signed_header.header, &next) {
                block = self.replace_primary(wanted, true)?;
            }
            if wanted == target {
                self.check_commit(&block)?;
                return Ok(block);
            }
            next = block.signed_header.header;
        }
    }

    fn check_commit(&self, block: &LightBlock) -> Result<(), Error> {
        let commit = &block.signed_header.commit;
        let height = height(block);
        block
            .validator_set
            .verify_commit_light(
                &self.chain_id,
                &commit.block_id,
                height,
                commit,
                false,
            )
            .map_err(|err| Error::Verify {
                from: height,
                to: height,
                reason: err.into(),
            })
    }

    /// Asks the primary, and then the witnesses if it does not have the block.
    fn fetch(&mut self, height: i64) -> Result<LightBlock, Error> {
        let result = self.primary.light_block(Some(height)).and_then(|block| {
            check_block(&self.chain_id, &block, Some(height))?;
            Ok(block)
        });
        result.or_else(|err| {
            tracing::info!(node = self.primary.name(), height, %err, "asking another node");
            self.replace_primary(height, matches!(err, ProviderError::Bad(_)))
        })
    }

    /// Makes the first witness that has the block the primary, and returns its
    /// block. The old primary becomes a witness unless it is to be removed.
    fn replace_primary(
        &mut self,
        height: i64,
        remove: bool,
    ) -> Result<LightBlock, Error> {
        let mut last = Error::NoWitnesses;
        let mut i = 0;
        while i < self.witnesses.len() {
            let result = self.witnesses[i].light_block(Some(height));
            let result = result.and_then(|block| {
                check_block(&self.chain_id, &block, Some(height))?;
                Ok(block)
            });
            match result {
                Ok(_) if remove && self.witnesses.len() == 1 => {
                    return Err(Error::NoWitnesses);
                }
                Ok(block) => {
                    let new = self.witnesses.remove(i);
                    let old = std::mem::replace(&mut self.primary, new);
                    if !remove {
                        self.witnesses.push(old);
                    }
                    return Ok(block);
                }
                Err(err) => {
                    self.log(i, &err);
                    if matches!(err, ProviderError::Bad(_)) {
                        self.witnesses.remove(i);
                    } else {
                        i += 1;
                    }
                    last = err.into();
                }
            }
        }
        Err(last)
    }

    /// Compares a verified block with the witnesses. At least one must agree,
    /// and none may prove another block.
    fn confirm(
        &mut self,
        trusted: &LightBlock,
        target: &LightBlock,
        now: Time,
    ) -> Result<(), Error> {
        let (mut agreed, mut bad) = (false, vec![]);
        for (i, witness) in self.witnesses.iter().enumerate() {
            match self.compare(i, target) {
                Answer::Same => agreed = true,
                Answer::Nothing(err) => self.log(i, &err),
                Answer::Bad(err) => {
                    self.log(i, &err);
                    bad.push(i);
                }
                Answer::Conflict(other) => {
                    let name = witness.name().to_owned();
                    match self.bisect(&**witness, trusted, &other, now) {
                        Ok(()) => {
                            return Err(Error::Attack {
                                witness: name,
                                height: height(&other),
                            });
                        }
                        Err(err) => {
                            tracing::info!(name, %err, "dropping a node that cannot prove its block");
                            bad.push(i);
                        }
                    }
                }
                Answer::OtherPriorities => {
                    let name = witness.name().into();
                    return Err(Error::Disagreement(name, height(target)));
                }
            }
        }
        self.drop_witnesses(bad)?;
        if agreed {
            Ok(())
        } else {
            Err(Error::Unconfirmed(height(target)))
        }
    }

    fn compare(&self, witness: usize, block: &LightBlock) -> Answer {
        let source = &self.witnesses[witness];
        let ask = |height| -> Result<LightBlock, ProviderError> {
            let other = source.light_block(height)?;
            check_block(&self.chain_id, &other, height)?;
            Ok(other)
        };
        let failed = |err: ProviderError| match err {
            ProviderError::Bad(_) => Answer::Bad(err),
            err => Answer::Nothing(err),
        };
        let time = |b: &LightBlock| b.signed_header.header.time;
        let wanted = height(block);

        let mut result = ask(Some(wanted));
        // The witness is behind, or the primary made up a future block. A
        // witness that is only behind gets time to catch up.
        let wait = 2 * self.options.max_clock_drift + self.options.max_block_lag;
        for wait in [wait, Duration::ZERO] {
            if result != Err(ProviderError::HeightTooHigh) {
                break;
            }
            match ask(None) {
                Err(err) => return failed(err),
                Ok(latest) if height(&latest) < wanted => {
                    if time(&latest) >= time(block) {
                        return Answer::Conflict(latest);
                    }
                    std::thread::sleep(wait);
                }
                Ok(_) => {}
            }
            result = ask(Some(wanted));
        }

        let other = match result {
            Ok(other) => other,
            Err(err) => return failed(err),
        };
        if hash(&other) != hash(block) {
            return Answer::Conflict(other);
        }
        // The header does not cover the priorities, but they decide who
        // proposes next.
        let priorities =
            |b: &LightBlock| b.validator_set.proposer_priority_hash();
        if priorities(&other) != priorities(block) {
            return Answer::OtherPriorities;
        }
        Answer::Same
    }

    fn drop_witnesses(&mut self, mut bad: Vec<usize>) -> Result<(), Error> {
        while let Some(i) = bad.pop() {
            self.witnesses.remove(i);
        }
        if self.witnesses.is_empty() {
            return Err(Error::NoWitnesses);
        }
        Ok(())
    }

    fn log(&self, witness: usize, err: &ProviderError) {
        let node = self.witnesses[witness].name();
        tracing::info!(node, %err, "a node did not confirm a block");
    }
}

/// Checks a provider's block, except for the signatures.
fn check_block(
    chain_id: &str,
    block: &LightBlock,
    wanted: Option<i64>,
) -> Result<(), ProviderError> {
    block
        .validate(chain_id)
        .map_err(|err| ProviderError::Bad(err.to_string()))?;
    if wanted.is_some_and(|wanted| wanted != height(block)) {
        return Err(ProviderError::Bad("block has another height".into()));
    }
    Ok(())
}

/// Whether `next` links to `header`. The hash covers all of it.
fn precedes(header: &Header, next: &Header) -> bool {
    header.hash() == next.last_block_id.hash && header.time < next.time
}

fn height(block: &LightBlock) -> i64 {
    block.signed_header.header.height
}

fn hash(block: &LightBlock) -> Hash {
    block.signed_header.header.hash()
}

#[cfg(test)]
#[path = "client_test.rs"]
pub(crate) mod tests;
