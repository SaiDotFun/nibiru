use revm::primitives::address;

use super::*;

/// The vectors of Go's `TestWasm20AliasRegistry`.
#[test]
fn aliases_are_derived_like_gos() {
    let contract: Vec<u8> = (0..32).collect();
    assert_eq!(
        derive_alias(6900, &contract, 0),
        address!("b5f40e5ee2cab16ba334c9e2d1da0dc5a06d1fb4")
    );
    assert_eq!(
        derive_alias(6900, &contract, 1),
        address!("8435de77b699220f45fccb55ff51cd9c5729cdbb")
    );
}

#[test]
fn an_address_is_bytes_or_hex_text() {
    let want = Some(Address::repeat_byte(0x3a));
    let digits = "3a".repeat(20);
    assert_eq!(eip55(&[0x3a; 20]), want);
    assert_eq!(eip55(digits.as_bytes()), want);
    assert_eq!(eip55(format!(" 0X{digits}\n").as_bytes()), want);
    for bad in [&digits[1..], &format!("0x0x{digits}"), "nope", "\u{ff}"] {
        assert_eq!(eip55(bad.as_bytes()), None, "{bad}");
    }
}
