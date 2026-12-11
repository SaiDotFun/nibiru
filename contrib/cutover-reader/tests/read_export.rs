use std::io::{self, BufRead, BufReader, Read};

use cutover_reader::{read_export, Summary, MAX_LINE_BYTES};

const VALID: &str = include_str!("fixtures/valid.jsonl");
const EMPTY: &str = include_str!("fixtures/empty.jsonl");
const VALID_DIGEST: &str =
    "9734d4a30e2c5a5d7352309709710f52c90443f80666065e17b7977d8ba3db5c";

#[test]
fn reads_decoded_entries_in_raw_key_order() {
    let input = BufReader::with_capacity(7, VALID.as_bytes());
    let mut seen = Vec::new();
    let summary = read_export(input, |entry| {
        seen.push((
            entry.store.to_owned(),
            entry.key.to_vec(),
            entry.value.to_vec(),
        ));
        Ok(())
    })
    .unwrap();

    assert_eq!(
        summary,
        Summary {
            height: 42,
            entries: 6,
            sha256: VALID_DIGEST.into()
        }
    );
    assert_eq!(
        seen,
        [
            ("a".into(), vec![], vec![0]),
            ("a".into(), vec![0], vec![]),
            ("a".into(), vec![0, 0], vec![251, 255]),
            ("a".into(), vec![255], vec![1, 2, 3]),
            ("bank".into(), vec![0], vec![1]),
            ("é".into(), vec![0], vec![2]),
        ]
    );
}

#[test]
fn accepts_an_empty_export() {
    let summary =
        read_export(EMPTY.as_bytes(), |_| panic!("unexpected entry")).unwrap();
    assert_eq!(
        summary,
        Summary {
            height: 1,
            entries: 0,
            sha256: "e92ef067664a1fd8767f85ea92d1dbe8d9ecb6c53551926893fea8a88e00f953".into(),
        }
    );
}

#[test]
fn rejects_invalid_records_and_order() {
    for (original, replacement, expected) in [
        (
            r#""version": 1"#,
            r#""version": 2"#,
            "unsupported export version",
        ),
        (
            r#""height": 42"#,
            r#""height": 0"#,
            "height must be positive",
        ),
        (
            r#""height": 42"#,
            r#""height": -1"#,
            "invalid export record",
        ),
        (
            r#""height": 42"#,
            r#""height": 42, "height": 42"#,
            "duplicate field",
        ),
        (
            r#""type": "header""#,
            r#""type": "header", "type": "header""#,
            "duplicate field",
        ),
        (
            r#""version": 1"#,
            r#""version": 1, "extra": 0"#,
            "unknown field",
        ),
        (
            r#"["a","bank","unused","é"]"#,
            r#"["","bank"]"#,
            "header stores",
        ),
        (
            r#"["a","bank","unused","é"]"#,
            r#"["a","a"]"#,
            "header stores",
        ),
        (
            r#"["a","bank","unused","é"]"#,
            r#"["é","a"]"#,
            "header stores",
        ),
        (
            r#""store":"bank""#,
            r#""store":"unknown""#,
            "undeclared store",
        ),
        (
            r#""store":"a","key":"AAA=""#,
            r#""store":"a","key":"AA==""#,
            "strictly sorted",
        ),
        (
            r#""store":"a","key":"AAA=""#,
            r#""store":"a","key":"""#,
            "strictly sorted",
        ),
        (
            r#""store":"a","key":"/w==""#,
            r#""store":"bank","key":"/w==""#,
            "strictly sorted",
        ),
        (r#""key":"AA==""#, r#""key":"AA""#, "invalid base64 key"),
        (r#""key":"AA==""#, r#""key":"AB==""#, "invalid base64 key"),
        (
            r#""value":"+/8=""#,
            r#""value":"-_8=""#,
            "invalid base64 value",
        ),
        (
            r#""value":"+/8=""#,
            r#""value":"+/8""#,
            "invalid base64 value",
        ),
        (
            r#""value":"+/8=""#,
            r#""value":"+/8==""#,
            "invalid base64 value",
        ),
        (r#""entries":6"#, r#""entries":5"#, "footer count mismatch"),
        (
            r#""value":"AQID""#,
            r#""value":"AQIE""#,
            "footer SHA-256 mismatch",
        ),
        (
            r#""height": 42"#,
            r#""height":42"#,
            "footer SHA-256 mismatch",
        ),
        (
            VALID_DIGEST,
            &VALID_DIGEST.to_uppercase(),
            "footer SHA-256 mismatch",
        ),
    ] {
        assert!(VALID.contains(original));
        let mutated = VALID.replacen(original, replacement, 1);
        assert_rejected(mutated.as_bytes(), expected);
    }
}

#[test]
fn rejects_invalid_framing() {
    let (header, rest) = VALID.split_once('\n').unwrap();
    let footer_start = VALID.find(r#"{"type":"footer""#).unwrap();
    assert_rejected(b"", "expected header");
    assert_rejected(rest.as_bytes(), "expected header");
    assert_rejected(b"[\"header\",1,42,[]]\n", "invalid export record");
    assert_rejected(
        format!("{header}\n{VALID}").as_bytes(),
        "unexpected header",
    );
    assert_rejected(&VALID.as_bytes()[..footer_start], "missing footer");
    assert_rejected(VALID.trim_end().as_bytes(), "missing its final newline");
    assert_rejected(format!("{VALID}\n").as_bytes(), "trailing bytes");
    assert_rejected(format!("{VALID}x").as_bytes(), "trailing bytes");
    assert_rejected(header.as_bytes(), "missing its final newline");

    let mut invalid_utf8 = VALID.as_bytes().to_vec();
    invalid_utf8[VALID.find('é').unwrap()] = 0xff;
    assert_rejected(&invalid_utf8, "record is not UTF-8");
}

#[test]
fn bounds_reads_for_oversized_records() {
    let mut input =
        BufReader::new(io::repeat(b' ').take((MAX_LINE_BYTES + 1) as u64));
    let error = read_export(&mut input, |_| Ok(())).unwrap_err();
    assert!(error.to_string().contains("export record exceeds"));
    assert_eq!(input.fill_buf().unwrap(), b" ");
}

fn assert_rejected(input: &[u8], expected: &str) {
    let error = read_export(input, |_| Ok(())).unwrap_err();
    assert!(
        format!("{error:#}").contains(expected),
        "expected {expected:?}, got {error:#}"
    );
}
