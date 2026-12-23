//! Exported private keys: ASCII armor around a key encrypted with a passphrase.

use anyhow::{anyhow, bail, ensure, Context, Result};
use base64::prelude::{Engine, BASE64_STANDARD};
use crypto_secretbox::aead::Aead;
use crypto_secretbox::{KeyInit, XSalsa20Poly1305};
use sha2::{Digest, Sha256};

use super::amino;
use crate::io::random;
use crate::pubkey::PrivateKey;

const KIND: &str = "TENDERMINT PRIVATE KEY";
const NONCE: usize = 24;
const BCRYPT_COST: u32 = 12;

pub fn encrypt(key: &PrivateKey, passphrase: &str) -> Result<String> {
    let salt = random::<16>()?;
    let nonce = random::<NONCE>()?;
    let sealed = cipher(passphrase, salt)?
        .encrypt(&nonce.into(), &*amino::private_key_bytes(key))
        .map_err(|_| anyhow!("encryption failed"))?;
    let data = [&nonce[..], &sealed].concat();
    let body = BASE64_STANDARD.encode(&data);
    let lines: Vec<&str> = (0..body.len())
        .step_by(64)
        .map(|i| &body[i..body.len().min(i + 64)])
        .collect();
    Ok(format!(
        "-----BEGIN {KIND}-----\nkdf: bcrypt\nsalt: {}\ntype: {}\n\n{}\n={}\n-----END {KIND}-----",
        hex::encode_upper(salt),
        key.algorithm(),
        lines.join("\n"),
        BASE64_STANDARD.encode(&crc24(&data).to_be_bytes()[1..]),
    ))
}

pub fn decrypt(armor: &str, passphrase: &str) -> Result<PrivateKey> {
    let mut lines = armor.lines().map(str::trim).skip_while(|l| !l.starts_with("-----BEGIN "));
    let first = lines.next().context("EOF")?;
    let kind = first.trim_start_matches("-----BEGIN ").trim_end_matches("-----");
    ensure!(kind == KIND, "unrecognized armor type: {kind}");
    let (mut kdf, mut salt) = ("", "");
    for line in lines.by_ref().take_while(|l| !l.is_empty()) {
        match line.split_once(": ") {
            Some(("kdf", value)) => kdf = value,
            Some(("salt", value)) => salt = value,
            Some(_) => {}
            None => bail!("invalid armor header {line:?}"),
        }
    }
    ensure!(kdf == "bcrypt", "unrecognized KDF type: {kdf}");
    ensure!(!salt.is_empty(), "missing salt bytes");
    let salt = hex::decode(salt).map_err(|e| anyhow!("error decoding salt: {e}"))?;
    let salt = salt.try_into().map_err(|_| anyhow!("salt len must be 16"))?;

    let (mut body, mut checksum) = (String::new(), None);
    for line in lines.take_while(|l| !l.starts_with("-----END ")) {
        match line.strip_prefix('=') {
            Some(sum) if sum.len() == 4 => checksum = Some(BASE64_STANDARD.decode(sum)?),
            _ => body.push_str(line),
        }
    }
    let data = BASE64_STANDARD.decode(body).context("invalid armor")?;
    let intact = checksum.is_none_or(|sum| sum == crc24(&data).to_be_bytes()[1..]);
    ensure!(intact, "invalid armor: wrong checksum");
    ensure!(data.len() > NONCE + 16, "ciphertext is too short");
    let (nonce, sealed) = data.split_at(NONCE);
    let plain = cipher(passphrase, salt)?
        .decrypt(nonce.into(), sealed)
        .map_err(|_| anyhow!("ciphertext decryption failed"))?;
    amino::private_key(&plain)
}

/// The key is the hash of bcrypt's whole output text.
fn cipher(passphrase: &str, salt: [u8; 16]) -> Result<XSalsa20Poly1305> {
    let hash = bcrypt::hash_with_salt(passphrase, BCRYPT_COST, salt)?;
    let text = hash.format_for_version(bcrypt::Version::TwoA);
    Ok(XSalsa20Poly1305::new(&Sha256::digest(text)))
}

/// The checksum of OpenPGP armor, RFC 4880 section 6.1.
fn crc24(data: &[u8]) -> u32 {
    data.iter().fold(0xB7_04CE, |crc, byte| {
        (0..8).fold(crc ^ u32::from(*byte) << 16, |crc, _| {
            let next = crc << 1;
            if next & 0x100_0000 != 0 { next ^ 0x186_4CFB } else { next }
        })
    })
}
