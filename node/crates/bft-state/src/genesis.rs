use std::fmt::Display;
use std::str::FromStr;
use std::time::UNIX_EPOCH;

use base64::prelude::{Engine, BASE64_STANDARD};
use nibiru_bft_types::*;
use serde::{Deserialize, Deserializer};
use serde_json::value::RawValue;

use crate::error::ensure;
use crate::{genesis_state, Error, Result};

/// A parsed `genesis.json`.
#[derive(Clone, Debug)]
pub struct Genesis {
    /// The state before `InitChain`.
    pub state: State,
    /// `app_state` exactly as it is in the file, for the application.
    pub app_state: Bytes,
}

// Go writes 64-bit integers as JSON strings.

#[derive(Deserialize)]
struct Doc {
    genesis_time: String,
    chain_id: String,
    #[serde(default, deserialize_with = "integer")]
    initial_height: i64,
    consensus_params: Option<Params>,
    validators: Option<Vec<GenesisValidator>>,
    #[serde(default)]
    app_hash: String,
    app_state: Option<Box<RawValue>>,
}

#[derive(Deserialize)]
struct GenesisValidator {
    #[serde(default)]
    address: String,
    pub_key: Key,
    #[serde(deserialize_with = "integer")]
    power: i64,
}

#[derive(Deserialize)]
struct Key {
    r#type: String,
    value: String,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Params {
    block: Block,
    evidence: Evidence,
    validator: ValidatorParams,
    version: App,
    abci: Abci,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Block {
    #[serde(deserialize_with = "integer")]
    max_bytes: i64,
    #[serde(deserialize_with = "integer")]
    max_gas: i64,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Evidence {
    #[serde(deserialize_with = "integer")]
    max_age_num_blocks: i64,
    #[serde(deserialize_with = "integer")]
    max_age_duration: i64,
    #[serde(deserialize_with = "integer")]
    max_bytes: i64,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct ValidatorParams {
    pub_key_types: Vec<String>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct App {
    #[serde(deserialize_with = "integer")]
    app: u64,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Abci {
    #[serde(deserialize_with = "integer")]
    vote_extensions_enable_height: i64,
}

fn integer<'de, D: Deserializer<'de>, T: FromStr<Err: Display>>(
    deserializer: D,
) -> std::result::Result<T, D::Error> {
    let text = String::deserialize(deserializer)?;
    text.parse().map_err(serde::de::Error::custom)
}

impl Genesis {
    /// Reads the file with Go's checks. Go replaces a missing genesis time by
    /// the current time, which would differ between nodes, so this refuses it.
    pub fn from_json(json: &[u8]) -> Result<Self> {
        let doc: Doc = serde_json::from_slice(json).map_err(invalid)?;
        ensure!(
            (1..=MAX_CHAIN_ID_LEN).contains(&doc.chain_id.len()),
            "genesis chain_id must have 1 to {MAX_CHAIN_ID_LEN} bytes"
        );
        ensure!(
            doc.initial_height >= 0,
            "genesis initial_height is negative"
        );
        let time =
            humantime::parse_rfc3339(&doc.genesis_time).map_err(invalid)?;
        let time = time.duration_since(UNIX_EPOCH).map_err(invalid)?;
        let time = Time::new(time.as_secs() as i64, time.subsec_nanos() as i32)?;
        let params = doc.consensus_params.map(ConsensusParams::from);
        let params = params.unwrap_or_default();
        params.validate()?;
        let validators = doc.validators.unwrap_or_default();
        let validators: Vec<_> =
            validators.iter().map(validator).collect::<Result<_>>()?;
        let validators = if validators.is_empty() {
            // `InitChain` has to return them.
            ValidatorSet::default()
        } else {
            ValidatorSet::new(validators)?
        };
        Ok(Self {
            state: genesis_state(
                doc.chain_id,
                time,
                doc.initial_height.max(1),
                params,
                validators,
                hex::decode(doc.app_hash).map_err(invalid)?.into(),
            ),
            app_state: doc.app_state.map_or_else(Bytes::new, |s| {
                Bytes::copy_from_slice(s.get().as_bytes())
            }),
        })
    }
}

fn validator(val: &GenesisValidator) -> Result<Validator> {
    ensure!(
        val.pub_key.r#type == "tendermint/PubKeyEd25519",
        "genesis validator has key type {:?}",
        val.pub_key.r#type
    );
    let key = BASE64_STANDARD
        .decode(&val.pub_key.value)
        .map_err(invalid)?;
    let key = key
        .try_into()
        .map_err(|_| invalid("genesis validator key does not have 32 bytes"))?;
    let key = PublicKey(key);
    ensure!(val.power > 0, "genesis validator has power {}", val.power);
    let address = hex::decode(&val.address).map_err(invalid)?;
    ensure!(
        address.is_empty() || address == key.address(),
        "genesis validator {} has the address of another key",
        val.address
    );
    Ok(Validator::new(key, val.power))
}

impl From<Params> for ConsensusParams {
    fn from(p: Params) -> Self {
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

fn invalid(reason: impl ToString) -> Error {
    Error::Invalid(format!("genesis file: {}", reason.to_string()))
}

#[cfg(test)]
mod tests {
    use super::*;
    use nibiru_bft_types::proto::{state as pb, Message};

    const JSON: &str = include_str!("../../bft/testdata/chain/genesis.json");

    #[test]
    fn makes_the_same_state_as_go() {
        let go = include_bytes!("../../bft/testdata/chain/genesis_state");
        let go = State::try_from(pb::State::decode(&go[..]).unwrap()).unwrap();
        let mut genesis = Genesis::from_json(JSON.as_bytes()).unwrap();
        genesis.state.software = go.software.clone();
        assert_eq!(genesis.state, go);
        assert!(genesis.app_state.is_empty());
    }

    #[test]
    fn keeps_the_application_state_as_written() {
        let app_state = r#"{ "b": 1.50,  "a": {} }"#;
        let json =
            JSON.replacen('{', &format!(r#"{{"app_state": {app_state},"#), 1);
        let genesis = Genesis::from_json(json.as_bytes()).unwrap();
        assert_eq!(genesis.app_state, app_state);
    }

    #[test]
    fn refuses_bad_files() {
        for (from, to) in [
            ("bft-record", ""),
            ("2026-12-23T", "yesterday"),
            (r#""initial_height": "1""#, r#""initial_height": "-1""#),
            (r#""initial_height": "1""#, r#""initial_height": 1"#),
            (r#""power": "10""#, r#""power": "0""#),
            ("PubKeyEd25519", "PubKeySecp256k1"),
            ("B29C76D6", "B29C76D7"),
            ("22020096", "0"),
        ] {
            let json = JSON.replacen(from, to, 1);
            assert_ne!(json, JSON, "{from}");
            assert!(
                Genesis::from_json(json.as_bytes()).is_err(),
                "{from} -> {to}"
            );
        }
    }
}
