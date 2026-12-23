//! Account addresses in the Go node's format and with its error text.

use bech32::{u5, Bech32Writer, FromBase32, ToBase32, Variant, WriteBase32};
use cosmwasm_vm::{BackendApi, BackendError, BackendResult, GasInfo};

use crate::gas::MULTIPLIER;

#[derive(Clone, Copy)]
pub struct NibiApi;

impl BackendApi for NibiApi {
    fn canonical_address(&self, human: &str) -> BackendResult<Vec<u8>> {
        let result = decode(human).map_err(BackendError::user_err);
        (result, GasInfo::with_cost(4 * MULTIPLIER))
    }

    fn human_address(&self, canonical: &[u8]) -> BackendResult<String> {
        let result = verify_length(canonical).map(|()| encode(canonical));
        (
            result.map_err(BackendError::user_err),
            GasInfo::with_cost(5 * MULTIPLIER),
        )
    }
}

pub fn encode(address: &[u8]) -> String {
    bech32::encode("nibi", address.to_base32(), Variant::Bech32)
        .expect("fixed valid HRP and base32 data")
}

/// Decodes text that may not be UTF-8.
pub(crate) fn decode_bytes(text: &[u8]) -> Result<Vec<u8>, String> {
    match std::str::from_utf8(text) {
        Ok(text) => decode(text),
        Err(_) => {
            let error = decode_cosmos(text).err().unwrap_or_default();
            Err(bech32_error(error))
        }
    }
}

pub fn decode(human: &str) -> Result<Vec<u8>, String> {
    if human.trim().is_empty() {
        return Err("empty address string is not allowed".into());
    }
    let (prefix, words) = match bech32::decode(human) {
        Ok((prefix, words, Variant::Bech32)) if human.len() <= 1023 => {
            (prefix, words)
        }
        _ => decode_cosmos(human.as_bytes()).map_err(bech32_error)?,
    };
    let bytes = Vec::from_base32(&words)
        .map_err(|_| bech32_error("invalid incomplete group"))?;
    if prefix != "nibi" {
        return Err(format!(
            "invalid Bech32 prefix; expected nibi, got {prefix}"
        ));
    }
    verify_length(&bytes)?;
    Ok(bytes)
}

fn bech32_error(error: impl std::fmt::Display) -> String {
    format!("decoding bech32 failed: {error}")
}

// Match the Cosmos decoder's error strings and its longer allowed HRP.
fn decode_cosmos(text: &[u8]) -> Result<(String, Vec<u5>), String> {
    if !(8..=1023).contains(&text.len()) {
        return Err(format!("invalid bech32 string length {}", text.len()));
    }
    let (mut upper, mut lower) = (false, false);
    for &byte in text {
        if !(33..=126).contains(&byte) {
            return Err(format!(
                "invalid character in string: '{}'",
                char::from(byte)
            ));
        }
        upper |= byte.is_ascii_uppercase();
        lower |= byte.is_ascii_lowercase();
        if upper && lower {
            return Err("string not all lowercase or all uppercase".into());
        }
    }
    // Every byte is ASCII here.
    let human = String::from_utf8_lossy(text).to_ascii_lowercase();
    let separator = human.rfind('1').unwrap_or(0);
    if separator == 0 || separator + 7 > human.len() {
        let index = human.rfind('1').map_or(-1, |index| index as isize);
        return Err(format!("invalid separator index {index}"));
    }
    let prefix = &human[..separator];
    let payload = &human[separator + 1..];
    let alphabet = b"qpzry9x8gf2tvdw0s3jn54khce6mua7l";
    let mut words = payload
        .bytes()
        .map(|byte| {
            alphabet
                .iter()
                .position(|&symbol| symbol == byte)
                .map(|index| u5::try_from_u8(index as u8).expect("base32 digit"))
                .ok_or_else(|| {
                    format!("invalid character not part of charset: {byte}")
                })
        })
        .collect::<Result<Vec<_>, _>>()?;
    words.truncate(words.len() - 6);

    let mut expected = String::new();
    let mut writer = Bech32Writer::new(prefix, Variant::Bech32, &mut expected)
        .expect("write to string");
    writer.write(&words).expect("write to string");
    writer.finalize().expect("write to string");
    if human != expected {
        let actual = &human[human.len() - 6..];
        let expected = &expected[expected.len() - 6..];
        return Err(format!(
            "invalid checksum (expected {expected} got {actual})"
        ));
    }
    Ok((prefix.to_string(), words))
}

fn verify_length(address: &[u8]) -> Result<(), String> {
    match address.len() {
        0 => Err("addresses cannot be empty: unknown address".into()),
        length if length > 255 => Err(format!(
            "address max length is 255, got {length}: unknown address"
        )),
        _ => Ok(()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn invalid_text_fails_with_the_words_of_go() {
        let error = |text: &[u8]| decode_bytes(text).unwrap_err();
        let failed = "decoding bech32 failed: ";
        let short = format!("{failed}invalid bech32 string length 1");
        assert_eq!(error(b"\xff"), short);
        let long = format!("{failed}invalid character in string: 'ÿ'");
        assert_eq!(error(b"nibi1aaaa\xff"), long);
    }

    #[test]
    fn nibi_addresses_preserve_bytes_and_charge_vm_gas() {
        let raw = vec![126; 32];
        let (human, gas) = NibiApi.human_address(&raw);
        assert_eq!(gas, GasInfo::with_cost(5 * MULTIPLIER));
        let human = human.unwrap();
        assert!(human.starts_with("nibi1"));
        assert_eq!(
            NibiApi.canonical_address(&human.to_ascii_uppercase()),
            (Ok(raw), GasInfo::with_cost(4 * MULTIPLIER))
        );
        assert_eq!(
            NibiApi.canonical_address("nibi").0,
            Err(BackendError::user_err(bech32_error(
                "invalid bech32 string length 4"
            )))
        );
    }
}
