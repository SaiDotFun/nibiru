//! Public keys: addresses, the form accounts store, and signature checks.

use k256::ecdsa::signature::hazmat::PrehashVerifier;
use k256::elliptic_curve::ops::Reduce;
use k256::elliptic_curve::sec1::ToEncodedPoint;
use nibiru_node_fees::{sdk, Error, Result};
use nibiru_node_tx::PubKey;
use prost::Message;
use prost_types::Any;
use ripemd::Ripemd160;
use sha2::{Digest, Sha256};
use sha3::Keccak256;

const SECP256K1: &str = "/cosmos.crypto.secp256k1.PubKey";
const SECP256R1: &str = "/cosmos.crypto.secp256r1.PubKey";
const ED25519: &str = "/cosmos.crypto.ed25519.PubKey";
const ETH_SECP256K1: &str = "/ethermint.crypto.v1.ethsecp256k1.PubKey";
const MULTISIG: &str = "/cosmos.crypto.multisig.LegacyAminoPubKey";

#[derive(Clone, PartialEq, Message)]
struct KeyBytes {
    #[prost(bytes = "vec", tag = "1")]
    key: Vec<u8>,
}

#[derive(Clone, PartialEq, Message)]
struct MultisigKey {
    #[prost(uint32, tag = "1")]
    threshold: u32,
    #[prost(message, repeated, tag = "2")]
    public_keys: Vec<Any>,
}

/// The form an account stores its key in.
pub(crate) fn to_any(key: &PubKey) -> Any {
    let (url, value) = match key {
        PubKey::Secp256k1(k) => {
            (SECP256K1, KeyBytes { key: k.clone() }.encode_to_vec())
        }
        PubKey::Secp256r1(k) => {
            (SECP256R1, KeyBytes { key: k.clone() }.encode_to_vec())
        }
        PubKey::Ed25519(k) => {
            (ED25519, KeyBytes { key: k.clone() }.encode_to_vec())
        }
        PubKey::EthSecp256k1(k) => {
            (ETH_SECP256K1, KeyBytes { key: k.clone() }.encode_to_vec())
        }
        PubKey::Multisig { threshold, keys } => {
            let public_keys = keys.iter().map(to_any).collect();
            (
                MULTISIG,
                MultisigKey {
                    threshold: *threshold,
                    public_keys,
                }
                .encode_to_vec(),
            )
        }
        PubKey::Other { type_url } => (type_url.as_str(), vec![]),
    };
    Any {
        type_url: url.into(),
        value,
    }
}

/// Reads a key from an account. Recursion ends because each level is shorter.
pub(crate) fn from_any(any: &Any) -> Result<PubKey> {
    let corrupt = |why: String| {
        Error::Node(nibiru_node_types::Error::Store(format!(
            "account public key: {why}"
        )))
    };
    if any.type_url == MULTISIG {
        let key = MultisigKey::decode(any.value.as_slice())
            .map_err(|e| corrupt(e.to_string()))?;
        let keys = key
            .public_keys
            .iter()
            .map(from_any)
            .collect::<Result<_>>()?;
        return Ok(PubKey::Multisig {
            threshold: key.threshold,
            keys,
        });
    }
    let key = KeyBytes::decode(any.value.as_slice())
        .map_err(|e| corrupt(e.to_string()))?
        .key;
    Ok(match any.type_url.as_str() {
        SECP256K1 => PubKey::Secp256k1(key),
        SECP256R1 => PubKey::Secp256r1(key),
        ED25519 => PubKey::Ed25519(key),
        ETH_SECP256K1 => PubKey::EthSecp256k1(key),
        url => PubKey::Other {
            type_url: url.into(),
        },
    })
}

/// The account address that a key controls. Empty for an Ethereum key that is
/// not on the curve, as in Go, and for types that no account signs with.
pub fn address(key: &PubKey) -> Result<Vec<u8>> {
    Ok(match key {
        PubKey::Secp256k1(k) if k.len() == 33 => {
            Ripemd160::digest(Sha256::digest(k)).to_vec()
        }
        PubKey::Ed25519(k) if k.len() == 32 => Sha256::digest(k)[..20].to_vec(),
        PubKey::Secp256k1(_) | PubKey::Ed25519(_) => {
            return Err(sdk::panicked("length of pubkey is incorrect"))
        }
        // The decoder lets only an absent key through with another length.
        PubKey::Secp256r1(k) if k.len() != 33 => {
            return Err(sdk::panicked("nil pointer dereference"))
        }
        PubKey::Secp256r1(k) => {
            let kind = Sha256::digest(&SECP256R1[1..]);
            Sha256::new()
                .chain_update(kind)
                .chain_update(k)
                .finalize()
                .to_vec()
        }
        PubKey::EthSecp256k1(k) => match k256::PublicKey::from_sec1_bytes(k) {
            Ok(point) if k.len() == 33 => {
                Keccak256::digest(&point.to_encoded_point(false).as_bytes()[1..])
                    [12..]
                    .to_vec()
            }
            _ => vec![],
        },
        PubKey::Other { .. } => vec![],
        PubKey::Multisig { .. } => {
            Sha256::digest(amino_bytes(key, &[])?)[..20].to_vec()
        }
    })
}

/// Amino binary, which multisig addresses hash. Go does not register Ethereum
/// keys in the codec for addresses and writes them without a prefix. Its
/// general codec has one, so the caller passes `eth_prefix`. Go panics on
/// secp256r1 keys in both.
pub(crate) fn amino_bytes(key: &PubKey, eth_prefix: &[u8]) -> Result<Vec<u8>> {
    let (prefix, body): (&[u8], _) = match key {
        PubKey::Secp256k1(k) => (&[0xEB, 0x5A, 0xE9, 0x87], length_delimited(k)),
        PubKey::Ed25519(k) => (&[0x16, 0x24, 0xDE, 0x64], length_delimited(k)),
        PubKey::EthSecp256k1(k) => (eth_prefix, length_delimited(k)),
        PubKey::Multisig { threshold, keys } => {
            #[derive(Clone, PartialEq, Message)]
            struct AminoMultisig {
                #[prost(uint32, tag = "1")]
                threshold: u32,
                #[prost(bytes = "vec", repeated, tag = "2")]
                keys: Vec<Vec<u8>>,
            }
            let keys = keys
                .iter()
                .map(|k| amino_bytes(k, eth_prefix))
                .collect::<Result<_>>()?;
            let body = AminoMultisig {
                threshold: *threshold,
                keys,
            }
            .encode_to_vec();
            (&[0x22, 0xC1, 0xF7, 0xE2], body)
        }
        PubKey::Secp256r1(_) | PubKey::Other { .. } => {
            return Err(sdk::panicked(
                "public key type is not registered for amino",
            ))
        }
    };
    Ok([prefix, &body].concat())
}

fn length_delimited(bytes: &[u8]) -> Vec<u8> {
    let mut out = vec![];
    prost::encoding::encode_varint(bytes.len() as u64, &mut out);
    out.extend_from_slice(bytes);
    out
}

/// Checks a 64-byte `r | s` signature by a single key. Ethereum keys also
/// allow a 65th byte, which is ignored. High `s` values never pass.
///
/// Ed25519 is always false: the gas step rejects those keys before this one.
pub(crate) fn verify_single(
    key: &PubKey,
    message: &[u8],
    signature: &[u8],
) -> bool {
    match key {
        PubKey::Secp256k1(k) => {
            let Ok(rs) = <&[u8; 64]>::try_from(signature) else {
                return false;
            };
            // Go reduces r and s modulo the group order instead of refusing
            // values above it.
            let reduce = |half: &[u8]| {
                <k256::Scalar as Reduce<k256::U256>>::reduce(
                    k256::U256::from_be_slice(half),
                )
            };
            let signature = k256::ecdsa::Signature::from_scalars(
                reduce(&rs[..32]),
                reduce(&rs[32..]),
            );
            signature.is_ok_and(|s| verify_k256(k, &Sha256::digest(message), &s))
        }
        PubKey::EthSecp256k1(k) => {
            let signature = if signature.len() == 65 {
                &signature[..64]
            } else {
                signature
            };
            k256::ecdsa::Signature::from_slice(signature)
                .is_ok_and(|s| verify_k256(k, &Keccak256::digest(message), &s))
        }
        PubKey::Secp256r1(k) => {
            let key = p256::ecdsa::VerifyingKey::from_sec1_bytes(k);
            let signature = p256::ecdsa::Signature::from_slice(signature);
            match (key, signature) {
                (Ok(key), Ok(s)) => {
                    s.normalize_s().is_none()
                        && key
                            .verify_prehash(&Sha256::digest(message), &s)
                            .is_ok()
                }
                _ => false,
            }
        }
        PubKey::Ed25519(_) | PubKey::Multisig { .. } | PubKey::Other { .. } => {
            false
        }
    }
}

fn verify_k256(
    key: &[u8],
    hash: &[u8],
    signature: &k256::ecdsa::Signature,
) -> bool {
    signature.normalize_s().is_none()
        && k256::ecdsa::VerifyingKey::from_sec1_bytes(key)
            .is_ok_and(|key| key.verify_prehash(hash, signature).is_ok())
}

/// `0x` and the EIP-55 checksum form.
pub(crate) fn eth_address_text(address: &[u8; 20]) -> String {
    let lower = hex::encode(address);
    let hash = Keccak256::digest(lower.as_bytes());
    let digits = lower.char_indices().map(|(i, c)| {
        let nibble = hash[i / 2] >> (4 * (1 - i % 2)) & 0xF;
        if nibble >= 8 {
            c.to_ascii_uppercase()
        } else {
            c
        }
    });
    "0x".chars().chain(digits).collect()
}
