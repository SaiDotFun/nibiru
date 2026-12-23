use super::*;

/// A message that uses `used` gas but needs a limit of `needed` to finish.
fn needs(used: u64, needed: u64) -> impl Fn(u64) -> Result<Option<Receipt>> {
    move |gas| {
        let vm_error = if gas < needed { "out of gas" } else { "" };
        Ok(Some(Receipt {
            gas_used: used,
            vm_error: vm_error.into(),
            ..Default::default()
        }))
    }
}

#[test]
fn an_estimate_works_and_is_close() {
    for (used, needed) in [(21_000, 21_000), (50_000, 64_321), (1, 9_999_999)] {
        let got = search(25_000_000, needs(used, needed)).unwrap();
        assert!(got >= needed);
        assert!((got - needed) as f64 / got as f64 <= TOLERANCE, "{got}");
    }
    let refused = search(1_000, needs(500, 2_000)).unwrap_err();
    assert!(refused.to_string().contains("exceeds allowance (1000)"));
}

#[test]
fn reverts_say_why() {
    let word = |n: u64| U256::from(n).to_be_bytes::<32>();
    let text = [
        &[0x08, 0xc3, 0x79, 0xa0][..],
        &word(32),
        &word(2),
        b"no",
        &[0; 30],
    ]
    .concat();
    assert_eq!(revert_reason(&text).as_deref(), Some("no"));
    let panic = |code| [&[0x4e, 0x48, 0x7b, 0x71][..], &word(code)[..]].concat();
    assert_eq!(revert_reason(&panic(1)).as_deref(), Some("assert(false)"));
    assert_eq!(
        revert_reason(&panic(0x99)).as_deref(),
        Some("unknown panic code: 0x99")
    );
    // Offsets and lengths come from a contract and may be anything.
    let far = [&[0x08, 0xc3, 0x79, 0xa0][..], &[0xff; 32], &word(2)].concat();
    assert_eq!(revert_reason(&far), None);
    let long = [&[0x08, 0xc3, 0x79, 0xa0][..], &word(32), &[0xff; 32]].concat();
    assert_eq!(revert_reason(&long), None);
    assert!(revert_text(&long).contains("undecodable"));
    assert_eq!(revert_text(&[]), "execution reverted");
}

#[test]
fn a_client_can_only_lower_the_gas_limit() {
    assert_eq!(gas_cap(0), GAS_CAP);
    assert_eq!(gas_cap(30_000), 30_000);
    assert_eq!(gas_cap(u64::MAX), GAS_CAP);
    let args = CallArgs::parse(br#"{"gas":"0xffffffffffffffff"}"#).unwrap();
    let msg = args.message(gas_cap(u64::MAX), 0, false).unwrap();
    assert_eq!(msg.gas_limit, GAS_CAP);
}

#[test]
fn an_estimate_stops_at_its_time_limit() {
    let now = Instant::now();
    assert!(check_time(now + ESTIMATE_TIME).is_ok());
    let late = check_time(now).unwrap_err().to_string();
    assert!(late.contains("DeadlineExceeded"), "{late}");
}
