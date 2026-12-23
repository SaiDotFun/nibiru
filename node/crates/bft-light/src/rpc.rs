use std::time::Duration;

use base64::prelude::{Engine, BASE64_STANDARD};
use nibiru_bft_types::{
    BlockId, BlockParams, Bytes, Commit, CommitSig, ConsensusParams,
    EvidenceParams, Header, LightBlock, PartSetHeader, PublicKey, SignedHeader,
    Time, Validator, ValidatorSet, Version,
};
use serde::de::{DeserializeOwned, Error as _};
use serde::{Deserialize, Deserializer};
use time::format_description::well_known::Rfc3339;
use time::OffsetDateTime;

use crate::{Provider, ProviderError};

/// For each request, as in Go.
const TIMEOUT: Duration = Duration::from_secs(5);
const ATTEMPTS: u32 = 3;
const MAX_RESPONSE: u64 = 16 << 20;
const PER_PAGE: usize = 100;
const MAX_PAGES: usize = 100;

/// A node that is asked over its RPC.
pub struct RpcProvider {
    url: String,
    agent: ureq::Agent,
}

impl RpcProvider {
    /// `url` is like `https://host:443`. Without a scheme it is HTTP.
    pub fn new(url: &str) -> Self {
        let url = url.trim_end_matches('/');
        let url = match url.split_once("://") {
            None => format!("http://{url}"),
            Some(("tcp", rest)) => format!("http://{rest}"),
            Some(_) => url.into(),
        };
        let config = ureq::Agent::config_builder()
            .timeout_global(Some(TIMEOUT))
            // The body of a failed request says why it failed.
            .http_status_as_error(false)
            .build();
        Self {
            url,
            agent: config.into(),
        }
    }

    fn get<T: DeserializeOwned>(&self, call: &str) -> Result<T, ProviderError> {
        let mut attempt = 1;
        loop {
            match self.get_once(call) {
                Err(ProviderError::NoResponse(_)) if attempt < ATTEMPTS => {
                    std::thread::sleep(Duration::from_millis(500) * attempt);
                    attempt += 1;
                }
                result => return result,
            }
        }
    }

    fn get_once<T: DeserializeOwned>(
        &self,
        call: &str,
    ) -> Result<T, ProviderError> {
        let silent =
            |err: ureq::Error| ProviderError::NoResponse(err.to_string());
        let url = format!("{}/{call}", self.url);
        let mut response = self.agent.get(&url).call().map_err(silent)?;
        let body = response.body_mut().with_config().limit(MAX_RESPONSE);
        let body = body.read_to_vec().map_err(silent)?;
        let reply: Reply<T> = serde_json::from_slice(&body).map_err(|err| {
            // A proxy in front of the node may answer for it.
            match response.status().is_success() {
                true => ProviderError::Bad(err.to_string()),
                false => {
                    ProviderError::NoResponse(response.status().to_string())
                }
            }
        })?;
        match reply {
            Reply {
                result: Some(result),
                ..
            } => Ok(result),
            Reply { error, .. } => {
                let RpcError { message, data } = error.unwrap_or_default();
                // The node has no codes for these.
                if data.contains("must be less than or equal to") {
                    Err(ProviderError::HeightTooHigh)
                } else if data.contains("is not available") {
                    Err(ProviderError::NotFound)
                } else {
                    Err(ProviderError::NoResponse(format!("{message}: {data}")))
                }
            }
        }
    }

    fn validators(&self, height: i64) -> Result<ValidatorSet, ProviderError> {
        let mut validators = vec![];
        for page in 1..=MAX_PAGES {
            let call = format!(
                "validators?height={height}&page={page}&per_page={PER_PAGE}"
            );
            let result: ValidatorsJson = self.get(&call)?;
            if result.validators.is_empty() {
                break;
            }
            for val in result.validators {
                validators.push(val.try_into()?);
            }
            if validators.len() >= result.total {
                break;
            }
        }
        ValidatorSet::from_existing(validators).map_err(bad)
    }
}

impl Provider for RpcProvider {
    fn name(&self) -> &str {
        &self.url
    }

    fn light_block(
        &self,
        height: Option<i64>,
    ) -> Result<LightBlock, ProviderError> {
        let call = match height {
            Some(height) => format!("commit?height={height}"),
            None => "commit".into(),
        };
        let result: CommitResult = self.get(&call)?;
        let SignedHeaderJson {
            header: Some(header),
            commit: Some(commit),
        } = result.signed_header
        else {
            // A node that starts at a later height and has no block yet.
            return Err(ProviderError::HeightTooHigh);
        };
        let signed_header = SignedHeader {
            header: header.into(),
            commit: commit.try_into()?,
        };
        Ok(LightBlock {
            validator_set: self.validators(signed_header.header.height)?,
            signed_header,
        })
    }

    fn consensus_params(
        &self,
        height: i64,
    ) -> Result<ConsensusParams, ProviderError> {
        let call = format!("consensus_params?height={height}");
        let result: ParamsResult = self.get(&call)?;
        Ok(result.consensus_params.into())
    }
}

fn bad(reason: impl ToString) -> ProviderError {
    ProviderError::Bad(reason.to_string())
}

// Go writes 64-bit integers as strings, hashes in hex and signatures in base64.

#[derive(Deserialize)]
struct Reply<T> {
    result: Option<T>,
    error: Option<RpcError>,
}

#[derive(Default, Deserialize)]
struct RpcError {
    #[serde(default)]
    message: String,
    #[serde(default)]
    data: String,
}

#[derive(Deserialize)]
struct CommitResult {
    signed_header: SignedHeaderJson,
}

#[derive(Deserialize)]
struct SignedHeaderJson {
    header: Option<HeaderJson>,
    commit: Option<CommitJson>,
}

#[derive(Deserialize)]
struct HeaderJson {
    version: VersionJson,
    chain_id: String,
    #[serde(deserialize_with = "integer")]
    height: i64,
    #[serde(deserialize_with = "timestamp")]
    time: Time,
    last_block_id: BlockIdJson,
    #[serde(deserialize_with = "hex_bytes")]
    last_commit_hash: Bytes,
    #[serde(deserialize_with = "hex_bytes")]
    data_hash: Bytes,
    #[serde(deserialize_with = "hex_bytes")]
    validators_hash: Bytes,
    #[serde(deserialize_with = "hex_bytes")]
    next_validators_hash: Bytes,
    #[serde(deserialize_with = "hex_bytes")]
    consensus_hash: Bytes,
    #[serde(deserialize_with = "hex_bytes")]
    app_hash: Bytes,
    #[serde(deserialize_with = "hex_bytes")]
    last_results_hash: Bytes,
    #[serde(deserialize_with = "hex_bytes")]
    evidence_hash: Bytes,
    #[serde(deserialize_with = "hex_bytes")]
    proposer_address: Bytes,
}

#[derive(Deserialize)]
struct VersionJson {
    #[serde(default, deserialize_with = "integer")]
    block: u64,
    #[serde(default, deserialize_with = "integer")]
    app: u64,
}

#[derive(Deserialize)]
struct BlockIdJson {
    #[serde(deserialize_with = "hex_bytes")]
    hash: Bytes,
    parts: PartsJson,
}

#[derive(Deserialize)]
struct PartsJson {
    total: u32,
    #[serde(deserialize_with = "hex_bytes")]
    hash: Bytes,
}

#[derive(Deserialize)]
struct CommitJson {
    #[serde(deserialize_with = "integer")]
    height: i64,
    round: i32,
    block_id: BlockIdJson,
    signatures: Vec<SignatureJson>,
}

#[derive(Deserialize)]
struct SignatureJson {
    block_id_flag: i32,
    #[serde(deserialize_with = "hex_bytes")]
    validator_address: Bytes,
    #[serde(deserialize_with = "timestamp")]
    timestamp: Time,
    signature: Option<String>,
}

#[derive(Deserialize)]
struct ValidatorsJson {
    validators: Vec<ValidatorJson>,
    #[serde(deserialize_with = "integer")]
    total: usize,
}

#[derive(Deserialize)]
struct ValidatorJson {
    pub_key: KeyJson,
    #[serde(deserialize_with = "integer")]
    voting_power: i64,
    #[serde(deserialize_with = "integer")]
    proposer_priority: i64,
}

#[derive(Deserialize)]
struct KeyJson {
    r#type: String,
    value: String,
}

#[derive(Deserialize)]
struct ParamsResult {
    consensus_params: ParamsJson,
}

#[derive(Deserialize)]
struct ParamsJson {
    block: BlockParamsJson,
    evidence: EvidenceParamsJson,
    validator: ValidatorParamsJson,
    version: VersionJson,
    abci: AbciParamsJson,
}

#[derive(Deserialize)]
struct BlockParamsJson {
    #[serde(deserialize_with = "integer")]
    max_bytes: i64,
    #[serde(deserialize_with = "integer")]
    max_gas: i64,
}

#[derive(Deserialize)]
struct EvidenceParamsJson {
    #[serde(deserialize_with = "integer")]
    max_age_num_blocks: i64,
    #[serde(deserialize_with = "integer")]
    max_age_duration: i64,
    #[serde(deserialize_with = "integer")]
    max_bytes: i64,
}

#[derive(Deserialize)]
struct ValidatorParamsJson {
    pub_key_types: Vec<String>,
}

#[derive(Deserialize)]
struct AbciParamsJson {
    #[serde(deserialize_with = "integer")]
    vote_extensions_enable_height: i64,
}

fn integer<'de, D: Deserializer<'de>, T>(deserializer: D) -> Result<T, D::Error>
where
    T: std::str::FromStr<Err: std::fmt::Display>,
{
    let text = String::deserialize(deserializer)?;
    text.parse().map_err(D::Error::custom)
}

fn hex_bytes<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> Result<Bytes, D::Error> {
    let text = String::deserialize(deserializer)?;
    hex::decode(text).map(Bytes::from).map_err(D::Error::custom)
}

/// Go's zero time, in absent signatures, is in the year 1.
fn timestamp<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> Result<Time, D::Error> {
    let text = String::deserialize(deserializer)?;
    let time =
        OffsetDateTime::parse(&text, &Rfc3339).map_err(D::Error::custom)?;
    Time::new(time.unix_timestamp(), time.nanosecond() as i32)
        .map_err(D::Error::custom)
}

impl From<HeaderJson> for Header {
    fn from(h: HeaderJson) -> Self {
        Self {
            version: Version {
                block: h.version.block,
                app: h.version.app,
            },
            chain_id: h.chain_id.into(),
            height: h.height,
            time: h.time,
            last_block_id: h.last_block_id.into(),
            last_commit_hash: h.last_commit_hash,
            data_hash: h.data_hash,
            validators_hash: h.validators_hash,
            next_validators_hash: h.next_validators_hash,
            consensus_hash: h.consensus_hash,
            app_hash: h.app_hash,
            last_results_hash: h.last_results_hash,
            evidence_hash: h.evidence_hash,
            proposer_address: h.proposer_address,
        }
    }
}

impl From<BlockIdJson> for BlockId {
    fn from(id: BlockIdJson) -> Self {
        Self {
            hash: id.hash,
            parts: PartSetHeader {
                total: id.parts.total,
                hash: id.parts.hash,
            },
        }
    }
}

impl TryFrom<CommitJson> for Commit {
    type Error = ProviderError;
    fn try_from(c: CommitJson) -> Result<Self, ProviderError> {
        let signature = |s: SignatureJson| {
            let signature = s.signature.unwrap_or_default();
            Ok(CommitSig {
                flag: s.block_id_flag.try_into().map_err(bad)?,
                validator_address: s.validator_address,
                timestamp: s.timestamp,
                signature: BASE64_STANDARD
                    .decode(signature)
                    .map_err(bad)?
                    .into(),
            })
        };
        Ok(Self {
            height: c.height,
            round: c.round,
            block_id: c.block_id.into(),
            signatures: c
                .signatures
                .into_iter()
                .map(signature)
                .collect::<Result<_, ProviderError>>()?,
        })
    }
}

impl TryFrom<ValidatorJson> for Validator {
    type Error = ProviderError;
    fn try_from(v: ValidatorJson) -> Result<Self, ProviderError> {
        if v.pub_key.r#type != "tendermint/PubKeyEd25519" {
            return Err(bad(format!("key type {:?}", v.pub_key.r#type)));
        }
        let key = BASE64_STANDARD.decode(&v.pub_key.value).map_err(bad)?;
        let key = key.try_into().map_err(|_| bad("key is not 32 bytes"))?;
        Ok(Self {
            proposer_priority: v.proposer_priority,
            ..Self::new(PublicKey(key), v.voting_power)
        })
    }
}

impl From<ParamsJson> for ConsensusParams {
    fn from(p: ParamsJson) -> Self {
        Self {
            block: BlockParams {
                max_bytes: p.block.max_bytes,
                max_gas: p.block.max_gas,
            },
            evidence: EvidenceParams {
                max_age_num_blocks: p.evidence.max_age_num_blocks,
                max_age_nanos: p.evidence.max_age_duration,
                max_bytes: p.evidence.max_bytes,
            },
            pub_key_types: p.validator.pub_key_types,
            app_version: p.version.app,
            vote_extensions_enable_height: p.abci.vote_extensions_enable_height,
        }
    }
}

#[cfg(test)]
#[path = "rpc_test.rs"]
mod tests;
