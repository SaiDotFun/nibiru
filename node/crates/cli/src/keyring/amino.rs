//! The amino encodings that keyrings still hold: exported private keys, and
//! records written before Cosmos SDK 0.46.

use anyhow::{bail, ensure, Context, Result};
use nibiru_std::proto::cosmos::crypto::hd::v1::Bip44Params;
use nibiru_std::proto::cosmos::crypto::keyring::v1::{record, Record};
use prost::encoding::{decode_varint, encode_varint};
use prost::Message;
use prost_types::Any;
use sha2::{Digest, Sha256};

use crate::pubkey::{self, PrivateKey};

const PRIVATE: &str = "tendermint/PrivKeySecp256k1";
const ETH_PRIVATE: &str = "ethermint/PrivKeyEthSecp256k1";

/// The four bytes that stand for a registered name.
fn prefix(name: &str) -> [u8; 4] {
    let hash = Sha256::digest(name);
    let zeros = |from: usize| from + hash[from..].iter().take_while(|b| **b == 0).count();
    let start = zeros(zeros(0) + 3);
    hash[start..start + 4].try_into().expect("four bytes")
}

pub fn private_key_bytes(key: &PrivateKey) -> Vec<u8> {
    let mut out = prefix(if key.ethereum { ETH_PRIVATE } else { PRIVATE }).to_vec();
    encode_varint(32, &mut out);
    out.extend(key.bytes());
    out
}

pub fn private_key(bytes: &[u8]) -> Result<PrivateKey> {
    let (name, body) = bytes.split_at_checked(4).context("private key is too short")?;
    let ethereum = name == prefix(ETH_PRIVATE);
    ensure!(ethereum || name == prefix(PRIVATE), "private key type is not supported");
    PrivateKey::new(length_prefixed(body)?, ethereum)
}

fn length_prefixed(mut bytes: &[u8]) -> Result<&[u8]> {
    let length = decode_varint(&mut bytes)?;
    ensure!(length == bytes.len() as u64, "wrong length prefix");
    Ok(bytes)
}

fn public_key(bytes: &[u8]) -> Result<Any> {
    #[derive(Clone, PartialEq, Message)]
    struct Threshold {
        #[prost(uint32, tag = "1")]
        threshold: u32,
        #[prost(bytes = "vec", repeated, tag = "2")]
        keys: Vec<Vec<u8>>,
    }
    let (name, body) = bytes.split_at_checked(4).context("public key is too short")?;
    if name == prefix("tendermint/PubKeyMultisigThreshold") {
        let Threshold { threshold, keys } = Threshold::decode(body)?;
        let keys = keys.iter().map(|k| public_key(k)).collect::<Result<_>>()?;
        return Ok(pubkey::multisig(threshold, keys));
    }
    let url = [
        ("tendermint/PubKeySecp256k1", pubkey::SECP256K1),
        ("ethermint/PubKeyEthSecp256k1", pubkey::ETH_SECP256K1),
        ("tendermint/PubKeyEd25519", pubkey::ED25519),
    ]
    .iter()
    .find(|(registered, _)| name == prefix(registered));
    let (_, url) = url.context("public key type is not supported")?;
    Ok(pubkey::single(url, length_prefixed(body)?.to_vec()))
}

/// All kinds of old records. They share their first two fields.
#[derive(Clone, PartialEq, Message)]
struct LegacyInfo {
    #[prost(string, tag = "1")]
    name: String,
    #[prost(bytes = "vec", tag = "2")]
    public_key: Vec<u8>,
    /// The private key of a local record and the path of a ledger one.
    #[prost(bytes = "vec", tag = "3")]
    third: Vec<u8>,
}

/// The third field of an offline record is its algorithm and the third of a
/// multisig its threshold, a number. So those two are read as this.
#[derive(Clone, PartialEq, Message)]
struct LegacyPublic {
    #[prost(string, tag = "1")]
    name: String,
    #[prost(bytes = "vec", tag = "2")]
    public_key: Vec<u8>,
}

/// Converts a record written by an old version.
pub fn legacy_record(bytes: &[u8]) -> Result<Record> {
    let bytes = length_prefixed(bytes)?;
    let (kind, body) = bytes.split_at_checked(4).context("record is too short")?;
    let is = |name: &str| kind == prefix(&format!("crypto/keys/{name}"));
    let LegacyPublic { name, public_key: key } = LegacyPublic::decode(body)?;
    let item = if is("localInfo") {
        let key = private_key(&LegacyInfo::decode(body)?.third)?;
        record::Item::Local(record::Local { priv_key: Some(key.to_any()) })
    } else if is("ledgerInfo") {
        let path = Bip44Params::decode(&*LegacyInfo::decode(body)?.third)?;
        record::Item::Ledger(record::Ledger { path: Some(path) })
    } else if is("offlineInfo") {
        record::Item::Offline(record::Offline {})
    } else if is("multiInfo") {
        record::Item::Multi(record::Multi {})
    } else {
        bail!("unknown record type {}", hex::encode(kind));
    };
    Ok(Record { name, pub_key: Some(public_key(&key)?), item: Some(item) })
}
