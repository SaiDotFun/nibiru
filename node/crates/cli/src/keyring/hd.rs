//! From a mnemonic to a private key: BIP-39 and BIP-32.

use anyhow::{anyhow, ensure, Context, Result};
use bip39::{Language, Mnemonic};
use hmac::{Hmac, Mac};
use k256::elliptic_curve::sec1::ToEncodedPoint;
use k256::{NonZeroScalar, Scalar};
use sha2::Sha512;

/// Go checks the words first and the checksum when it derives a key.
pub fn is_mnemonic(text: &str) -> bool {
    let words: Vec<_> = text.split_whitespace().collect();
    (12..=24).contains(&words.len())
        && words.len() % 3 == 0
        && words.iter().all(|w| Language::English.find_word(w).is_some())
}

pub fn new_mnemonic(entropy: &[u8]) -> Result<String> {
    Ok(Mnemonic::from_entropy(entropy)?.to_string())
}

/// The key at `path`, such as `m/44'/118'/0'/0/0`. An empty path is the master
/// key.
pub fn derive(mnemonic: &str, passphrase: &str, path: &str) -> Result<[u8; 32]> {
    Mnemonic::parse_in_normalized(
        Language::English,
        &mnemonic.split_whitespace().collect::<Vec<_>>().join(" "),
    )
    .map_err(|e| anyhow!("invalid mnemonic: {e}"))?;
    // Go hashes the text as it was typed.
    let salt = format!("mnemonic{passphrase}");
    let mut seed = [0; 64];
    pbkdf2::pbkdf2_hmac::<Sha512>(mnemonic.as_bytes(), salt.as_bytes(), 2048, &mut seed);

    let (mut key, mut chain) = hmac(b"Bitcoin seed", &[&seed]);
    if path.is_empty() {
        return Ok(key);
    }
    let path = path.trim_end_matches('/');
    ensure!(path.contains('/'), "path '{path}' doesn't contain '/' separators");
    let parts = path.split('/').enumerate();
    for (_, part) in parts.filter(|(i, part)| *i > 0 || part.trim() != "m") {
        let (digits, hardened) = match part.strip_suffix('\'') {
            Some(digits) => (digits, true),
            None => (part, false),
        };
        let index = digits.parse::<u32>().ok().filter(|n| *n < 1 << 31);
        let index = index.with_context(|| format!("invalid BIP 32 path {path}"))?;
        (key, chain) = child(&key, &chain, index, hardened)?;
    }
    Ok(key)
}

fn child(
    key: &[u8; 32],
    chain: &[u8; 32],
    index: u32,
    hardened: bool,
) -> Result<([u8; 32], [u8; 32])> {
    let invalid = || anyhow!("this path has no key, use another index");
    let parent = Option::<NonZeroScalar>::from(NonZeroScalar::from_repr((*key).into()))
        .ok_or_else(invalid)?;
    let (tweak, next) = if hardened {
        let index = (index | 1 << 31).to_be_bytes();
        hmac(chain, &[&[0], key, &index])
    } else {
        let public = k256::PublicKey::from_secret_scalar(&parent).to_encoded_point(true);
        hmac(chain, &[public.as_bytes(), &index.to_be_bytes()])
    };
    let tweak = Option::<Scalar>::from(<Scalar as k256::elliptic_curve::PrimeField>::from_repr(
        tweak.into(),
    ))
    .ok_or_else(invalid)?;
    let sum = tweak + *parent;
    ensure!(sum != Scalar::ZERO, invalid());
    Ok((sum.to_bytes().into(), next))
}

fn hmac(key: &[u8], parts: &[&[u8]]) -> ([u8; 32], [u8; 32]) {
    let mut mac = Hmac::<Sha512>::new_from_slice(key).expect("any length works");
    parts.iter().for_each(|part| mac.update(part));
    let bytes = mac.finalize().into_bytes();
    let half = |i: usize| bytes[i..i + 32].try_into().expect("32 bytes");
    (half(0), half(32))
}
