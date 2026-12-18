use super::Mode;
use bech32::{FromBase32, Variant};
use cosmwasm_std::{to_json_binary, Binary, StdError, StdResult, Uint256};
use nibiru_std::proto::cosmos::base::v1beta1::Coin;
use prost::Message;

#[cfg(target_arch = "wasm32")]
use cosmwasm_std::bench_module_kv_read;

#[cfg(not(target_arch = "wasm32"))]
fn bench_module_kv_read(_: &[u8]) -> Vec<u8> {
    panic!("module reads require the benchmark VM")
}

fn valid_denom(denom: &str) -> bool {
    (3..=128).contains(&denom.len())
        && denom.as_bytes()[0].is_ascii_alphabetic()
        && denom
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"/:._-".contains(&b))
}

fn address_bytes(address: &str) -> Option<Vec<u8>> {
    let (prefix, data, variant) = bech32::decode(address).ok()?;
    if prefix != "nibi" || variant != Variant::Bech32 {
        return None;
    }
    let bytes = Vec::from_base32(&data).ok()?;
    (1..=255).contains(&bytes.len()).then_some(bytes)
}

// Current balances are SDK integers. Older stores contain a protobuf Coin.
fn amount(value: &[u8], denom: &str) -> StdResult<String> {
    if !value.is_empty() && value.iter().all(u8::is_ascii_digit) {
        return Ok(std::str::from_utf8(value)
            .unwrap()
            .parse::<Uint256>()?
            .to_string());
    }
    let coin = Coin::decode(value)
        .map_err(|_| StdError::generic_err("invalid bank value"))?;
    if coin.denom != denom {
        return Err(StdError::generic_err("unexpected balance denomination"));
    }
    Ok(coin.amount.parse::<Uint256>()?.to_string())
}

fn invalid() -> StdError {
    StdError::generic_err("invalid module KV response")
}

// Each length follows its value. Fill slots backwards to preserve caller order.
fn unpack(
    mut data: &[u8],
    slots: &[usize],
    output: &mut [String],
    denom: Option<&str>,
) -> StdResult<()> {
    for &index in slots.iter().rev() {
        let (body, length) =
            data.split_at(data.len().checked_sub(4).ok_or_else(invalid)?);
        let len = u32::from_be_bytes(length.try_into().unwrap()) as usize;
        let (rest, section) =
            body.split_at(body.len().checked_sub(len).ok_or_else(invalid)?);
        output[index] = match section {
            [0, value @ ..] => match denom {
                Some(d) => amount(value, d)?,
                None => Binary::from(value).to_base64(),
            },
            [1] => {
                if denom.is_some() {
                    "0".into()
                } else {
                    String::new()
                }
            }
            [2] => "error".into(),
            _ => return Err(invalid()),
        };
        data = rest;
    }
    if !data.is_empty() {
        return Err(invalid());
    }
    Ok(())
}

pub(super) fn query(
    mode: Mode,
    addresses: Vec<String>,
    denom: String,
    width: usize,
) -> StdResult<Binary> {
    let diagnostic = matches!(
        mode,
        Mode::BytesOne | Mode::BytesBatch | Mode::BytesWide | Mode::BytesEcho
    );
    if !diagnostic && !valid_denom(&denom) {
        return Err(StdError::generic_err("invalid denomination"));
    }
    let mut output = vec![String::new(); addresses.len()];
    let mut request = Vec::with_capacity(1 + 31 * width.min(addresses.len()));
    let mut slots = Vec::with_capacity(width.min(addresses.len()));
    for (inputs, results) in
        addresses.chunks(width).zip(output.chunks_mut(width))
    {
        request.clear();
        request.push(1); // Bank module
        slots.clear();
        for (i, input) in inputs.iter().enumerate() {
            let start = request.len();
            if diagnostic {
                let key = Binary::from_base64(input)?;
                if matches!(mode, Mode::BytesEcho) {
                    // The fixture funds account 10000 + i with i + 1 unibi.
                    // Synthesize its actual output without a storage callback.
                    let id = key.get(14..22).ok_or_else(invalid)?;
                    let value = u64::from_be_bytes(id.try_into().unwrap())
                        .checked_sub(9999)
                        .ok_or_else(invalid)?;
                    results[i] =
                        Binary::from(value.to_string().as_bytes()).to_base64();
                    continue;
                }
                request.extend_from_slice(&key);
            } else {
                let Some(bytes) = address_bytes(input) else {
                    results[i] = "error".into();
                    continue;
                };
                request.extend_from_slice(&[2, bytes.len() as u8]);
                request.extend_from_slice(&bytes);
                request.extend_from_slice(denom.as_bytes());
            }
            request.extend_from_slice(
                &((request.len() - start) as u32).to_be_bytes(),
            );
            slots.push(i);
        }
        if !slots.is_empty() {
            let response = bench_module_kv_read(&request);
            unpack(
                &response,
                &slots,
                results,
                (!diagnostic).then_some(denom.as_str()),
            )?;
        }
    }
    to_json_binary(&output)
}

#[cfg(test)]
mod tests {
    use super::*;
    use bech32::ToBase32;

    #[test]
    fn account_and_denom_rules() {
        let bytes = [42u8; 20];
        let encode = |prefix, variant| {
            bech32::encode(prefix, bytes.to_base32(), variant).unwrap()
        };
        assert_eq!(
            address_bytes(&encode("nibi", Variant::Bech32)).unwrap(),
            bytes
        );
        assert!(address_bytes(&encode("cosmos", Variant::Bech32)).is_none());
        assert!(address_bytes(&encode("nibi", Variant::Bech32m)).is_none());
        assert!(address_bytes("invalid").is_none());
        assert!(valid_denom("unibi"));
        assert!(valid_denom("factory/nibi1foo/USDC.test:foo_1-2"));
        for bad in ["", "ab", "4abc", "x+y", &"x".repeat(129)] {
            assert!(!valid_denom(bad));
        }
    }

    #[test]
    fn balance_encodings() {
        let max = Uint256::MAX.to_string();
        let legacy = Coin {
            denom: "unibi".into(),
            amount: max.clone(),
        }
        .encode_to_vec();
        assert_eq!(amount(max.as_bytes(), "unibi").unwrap(), max);
        assert_eq!(amount(&legacy, "unibi").unwrap(), max);
        assert!(amount(&legacy, "other").is_err());
        for bad in ["", "-1", "foo", &format!("{max}0")] {
            assert!(amount(bad.as_bytes(), "unibi").is_err());
        }
    }

    #[test]
    fn ordered_responses_skip_invalid_addresses() {
        let mut out = vec!["error".to_owned(); 4];
        let data = b"\x0042\0\0\0\x03\x01\0\0\0\x01\x02\0\0\0\x01";
        unpack(data, &[0, 2, 3], &mut out, Some("unibi")).unwrap();
        assert_eq!(out, ["42", "error", "0", "error"]);
        unpack(data, &[0, 2, 3], &mut out, None).unwrap();
        assert_eq!(out, ["NDI=", "error", "", "error"]);
        for bad in [
            &data[..],
            &data[..3],
            b"\x03\0\0\0\x01",
            b"\x01x\0\0\0\x02",
            b"\0\0\0\0",
            b"\xff\xff\xff\xff",
        ] {
            assert!(unpack(bad, &[0], &mut out, None).is_err());
        }
    }
}
