use bech32::{FromBase32, ToBase32, Variant};
use nibiru_std::cw::{StdError, StdResult};

const PREFIX: &str = "nibi";

pub fn account_bytes(input: &str) -> StdResult<Vec<u8>> {
    let invalid = || {
        StdError::generic_err(format!("invalid Nibiru account address: {input}"))
    };
    let (prefix, words, variant) =
        bech32::decode(input).map_err(|_| invalid())?;
    let bytes = Vec::<u8>::from_base32(&words).map_err(|_| invalid())?;
    if prefix != PREFIX
        || variant != Variant::Bech32
        || bytes.is_empty()
        || bytes.len() > 255
    {
        return Err(invalid());
    }
    Ok(bytes)
}

pub fn evm_bytes(input: &str) -> Option<[u8; 20]> {
    let input = input
        .strip_prefix("0x")
        .or_else(|| input.strip_prefix("0X"))
        .unwrap_or(input);
    let mut bytes = [0; 20];
    hex::decode_to_slice(input, &mut bytes).ok()?;
    Some(bytes)
}

pub fn normalize_member(input: &str) -> StdResult<String> {
    let bytes = match evm_bytes(input) {
        Some(bytes) => bytes.to_vec(),
        None => account_bytes(input)?,
    };
    bech32::encode(PREFIX, bytes.to_base32(), Variant::Bech32)
        .map_err(|err| StdError::generic_err(err.to_string()))
}

pub fn validate_hook(input: &str) -> StdResult<()> {
    if !input.is_empty() && account_bytes(input)?.len() != 32 {
        return Err(StdError::generic_err(
            "wasm block hooks contract address must be 32 bytes",
        ));
    }
    Ok(())
}
