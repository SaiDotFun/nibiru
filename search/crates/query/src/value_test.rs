use super::*;

#[test]
fn decimals_compare_exactly() {
    let ordered = [
        "-10",
        "-9.5",
        "-0.01",
        "0",
        "0.09",
        "0.1",
        "9",
        "10",
        "10.000000000000000000001",
        "123456789012345678901234567890",
    ];
    for (i, a) in ordered.iter().enumerate() {
        for (j, b) in ordered.iter().enumerate() {
            let (a, b) = (
                Decimal::parse(a, true).unwrap(),
                Decimal::parse(b, true).unwrap(),
            );
            assert_eq!(a.cmp(&b), i.cmp(&j), "{a:?} {b:?}");
        }
    }
    for (a, b) in [("-0", "0"), ("+7.", "007.00"), (".5", "0.50")] {
        assert_eq!(Decimal::parse(a, true), Decimal::parse(b, true));
    }
    for bad in ["", ".", "-", "+-1", "1.2.3", "1e5", "0x1", "1_0", " 1"] {
        assert_eq!(Decimal::parse(bad, true), None, "{bad}");
    }
    assert_eq!(Decimal::parse("1.0", false), None);
}

#[test]
fn times_parse_like_go() {
    let time = |s| Timestamp::parse_time(s);
    let at = |seconds, nanos| Some(Timestamp { seconds, nanos });
    assert_eq!(time("1970-01-01T00:00:00Z"), at(0, 0));
    assert_eq!(time("2024-02-29T12:00:00Z"), at(1_709_208_000, 0));
    assert_eq!(time("2024-02-29T19:00:00+07:00"), at(1_709_208_000, 0));
    assert_eq!(time("1969-12-31T23:59:59.5Z"), at(-1, 500_000_000));
    // Short fractions are filled up to nine digits, longer ones are cut.
    for (fraction, nanos) in [
        ("123", 123_000_000),
        ("123000000", 123_000_000),
        ("000000001", 1),
        ("999999999999", 999_999_999),
    ] {
        let text = format!("1970-01-01T00:00:00.{fraction}Z");
        assert_eq!(Timestamp::parse_time(&text), at(0, nanos), "{text}");
    }
    assert_eq!(
        time("1970-01-01T5:00:00,1234567899Z"),
        at(18_000, 123_456_789)
    );
    assert_eq!(Timestamp::parse_date("2000-03-01"), at(951_868_800, 0));
    let bad = [
        "2023-02-29T00:00:00Z",
        "2024-01-01T24:00:00Z",
        "2024-01-01T00:00:60Z",
        "2024-01-01T00:00:00",
        "2024-01-01T00:00:00.Z",
        "2024-01-01T00:00:00Zx",
        "2024-01-01T:00:00Z",
    ];
    for s in bad {
        assert_eq!(time(s), None, "{s}");
    }
    assert_eq!(Timestamp::parse_date("1900-02-29"), None);
}
