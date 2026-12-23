//! Error text for a reverted call, as Go's `NewRevertError` writes it.

use alloy_primitives::{hex, U256};

pub fn revert_message(data: &[u8]) -> String {
    if data.is_empty() {
        return "execution reverted".into();
    }
    match reason(data) {
        Some(r) => format!("execution reverted with reason \"{r}\""),
        None => format!(
            "execution reverted with undecodable reason (raw hex: {})",
            hex::encode(data)
        ),
    }
}

/// Reads the ABI encoding of `Error(string)` or `Panic(uint256)`.
fn reason(data: &[u8]) -> Option<String> {
    let (selector, body) = data.split_at_checked(4)?;
    let word = |at: usize| {
        let bytes = body.get(at..at.checked_add(32)?)?;
        Some(U256::from_be_slice(bytes))
    };
    match selector {
        [0x08, 0xc3, 0x79, 0xa0] => {
            let at = usize::try_from(word(0)?).ok()?;
            let len = usize::try_from(word(at)?).ok()?;
            let start = at.checked_add(32)?;
            let text = body.get(start..start.checked_add(len)?)?;
            Some(String::from_utf8_lossy(text).into_owned())
        }
        [0x4e, 0x48, 0x7b, 0x71] => {
            let code = word(0)?;
            let known = match u64::try_from(code).ok() {
                Some(0x00) => "generic panic",
                Some(0x01) => "assert(false)",
                Some(0x11) => "arithmetic underflow or overflow",
                Some(0x12) => "division or modulo by zero",
                Some(0x21) => "enum overflow",
                Some(0x22) => "invalid encoded storage byte array accessed",
                Some(0x31) => {
                    "out-of-bounds array access; popping on an empty array"
                }
                Some(0x32) => "out-of-bounds access of an array or bytesN",
                Some(0x41) => "out of memory",
                Some(0x51) => "uninitialized function",
                _ => return Some(format!("unknown panic code: {code:#x}")),
            };
            Some(known.into())
        }
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reads_reasons_and_survives_bad_offsets() {
        let mut data = hex!("08c379a0").to_vec();
        data.extend(U256::from(32).to_be_bytes::<32>());
        data.extend(U256::from(3).to_be_bytes::<32>());
        data.extend(b"low");
        data.resize(4 + 96, 0);
        assert_eq!(
            revert_message(&data),
            "execution reverted with reason \"low\""
        );

        let mut panic = hex!("4e487b71").to_vec();
        panic.extend(U256::from(0x11).to_be_bytes::<32>());
        assert_eq!(
            revert_message(&panic),
            "execution reverted with reason \"arithmetic underflow or overflow\""
        );

        assert_eq!(revert_message(&[]), "execution reverted");
        for word in [U256::MAX, U256::from(1u64 << 40)] {
            data[4..36].copy_from_slice(&word.to_be_bytes::<32>());
            assert!(revert_message(&data).contains("undecodable"));
        }
    }
}
