//! Public and private keys in the forms that records and transactions hold.

use anyhow::{anyhow, bail, ensure, Result};
use bech32::{Bech32, Hrp};
use k256::ecdsa::signature::hazmat::PrehashVerifier;
use k256::ecdsa::{Signature, SigningKey, VerifyingKey};
use nibiru_node_tx::PubKey;
use nibiru_node_types::AnyMsg;
use prost::Message;
use prost_types::Any;
use sha2::{Digest, Sha256};
use sha3::Keccak256;

pub const SECP256K1: &str = "/cosmos.crypto.secp256k1.PubKey";
pub const ETH_SECP256K1: &str = "/ethermint.crypto.v1.ethsecp256k1.PubKey";
pub const ED25519: &str = "/cosmos.crypto.ed25519.PubKey";
pub const MULTISIG: &str = "/cosmos.crypto.multisig.LegacyAminoPubKey";
const SECP256K1_PRIVATE: &str = "/cosmos.crypto.secp256k1.PrivKey";
const ETH_SECP256K1_PRIVATE: &str = "/ethermint.crypto.v1.ethsecp256k1.PrivKey";

/// The message of every single key type.
#[derive(Clone, PartialEq, Message)]
pub struct KeyBytes {
    #[prost(bytes = "vec", tag = "1")]
    pub key: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
pub struct MultisigKey {
    #[prost(uint32, tag = "1")]
    pub threshold: u32,
    #[prost(message, repeated, tag = "2")]
    pub public_keys: Vec<Any>,
}

pub fn single(type_url: &str, key: Vec<u8>) -> Any {
    Any { type_url: type_url.into(), value: KeyBytes { key }.encode_to_vec() }
}

pub fn multisig(threshold: u32, public_keys: Vec<Any>) -> Any {
    let value = MultisigKey { threshold, public_keys }.encode_to_vec();
    Any { type_url: MULTISIG.into(), value }
}

/// The key as the transaction crate has it.
pub fn decoded(key: &Any) -> Result<PubKey> {
    if key.type_url == MULTISIG {
        let MultisigKey { threshold, public_keys } = MultisigKey::decode(&*key.value)?;
        let keys = public_keys.iter().map(decoded).collect::<Result<_>>()?;
        let sent = public_keys
            .into_iter()
            .map(|k| AnyMsg { type_url: k.type_url, value: k.value })
            .collect();
        return Ok(PubKey::Multisig { threshold, keys, sent });
    }
    let bytes = KeyBytes::decode(&*key.value)?.key;
    Ok(match key.type_url.as_str() {
        SECP256K1 => PubKey::Secp256k1(bytes),
        ETH_SECP256K1 => PubKey::EthSecp256k1(bytes),
        ED25519 => PubKey::Ed25519(bytes),
        "/cosmos.crypto.secp256r1.PubKey" => PubKey::Secp256r1(bytes),
        url => bail!("no concrete type registered for type URL {url}"),
    })
}

pub fn address(key: &Any) -> Result<Vec<u8>> {
    let address = nibiru_node_ante::address(&decoded(key)?).map_err(|e| anyhow!("{e}"))?;
    ensure!(!address.is_empty(), "invalid public key");
    Ok(address)
}

/// Bech32 with any prefix, such as `nibivaloper`.
pub fn bech32(prefix: &str, bytes: &[u8]) -> Result<String> {
    Ok(bech32::encode::<Bech32>(Hrp::parse(prefix)?, bytes)?)
}

/// An account address. The empty string is refused, as in Go.
pub fn parse_address(text: &str) -> Result<Vec<u8>> {
    ensure!(!text.trim().is_empty(), "empty address string is not allowed");
    nibiru_node_tx::from_bech32(text).map_err(|e| anyhow!("decoding bech32 failed: {}", e.msg))
}

/// A key that can sign.
#[derive(Clone)]
pub struct PrivateKey {
    key: SigningKey,
    /// `eth_secp256k1`, which hashes with Keccak-256.
    pub ethereum: bool,
}

impl PrivateKey {
    pub fn new(bytes: &[u8], ethereum: bool) -> Result<Self> {
        let key = SigningKey::from_slice(bytes).map_err(|_| anyhow!("invalid private key"))?;
        Ok(Self { key, ethereum })
    }

    pub fn from_any(any: &Any) -> Result<Self> {
        let ethereum = match any.type_url.as_str() {
            SECP256K1_PRIVATE => false,
            ETH_SECP256K1_PRIVATE => true,
            url => bail!("private keys of type {url} are not supported"),
        };
        Self::new(&KeyBytes::decode(&*any.value)?.key, ethereum)
    }

    pub fn to_any(&self) -> Any {
        let url = if self.ethereum { ETH_SECP256K1_PRIVATE } else { SECP256K1_PRIVATE };
        single(url, self.bytes())
    }

    pub fn bytes(&self) -> Vec<u8> {
        self.key.to_bytes().to_vec()
    }

    pub fn algorithm(&self) -> &'static str {
        if self.ethereum { "eth_secp256k1" } else { "secp256k1" }
    }

    pub fn public(&self) -> Any {
        let url = if self.ethereum { ETH_SECP256K1 } else { SECP256K1 };
        single(url, self.key.verifying_key().to_encoded_point(true).as_bytes().to_vec())
    }

    /// Deterministic, so Go gives the same bytes. An Ethereum signature has the
    /// recovery number at its end.
    pub fn sign(&self, message: &[u8]) -> Result<Vec<u8>> {
        let hash = if self.ethereum {
            Keccak256::digest(message).to_vec()
        } else {
            Sha256::digest(message).to_vec()
        };
        let (signature, recovery) = self.key.sign_prehash_recoverable(&hash)?;
        let mut bytes = signature.to_bytes().to_vec();
        if self.ethereum {
            bytes.push(recovery.to_byte());
        }
        Ok(bytes)
    }
}

/// Checks the signature of a single secp256k1 or Ethereum key.
pub fn verify(key: &PubKey, message: &[u8], signature: &[u8]) -> bool {
    let (key, hash, signature) = match key {
        PubKey::Secp256k1(key) => (key, Sha256::digest(message).to_vec(), signature),
        PubKey::EthSecp256k1(key) => {
            let signature = if signature.len() == 65 { &signature[..64] } else { signature };
            (key, Keccak256::digest(message).to_vec(), signature)
        }
        _ => return false,
    };
    let (Ok(key), Ok(signature)) =
        (VerifyingKey::from_sec1_bytes(key), Signature::from_slice(signature))
    else {
        return false;
    };
    signature.normalize_s().is_none() && key.verify_prehash(&hash, &signature).is_ok()
}
