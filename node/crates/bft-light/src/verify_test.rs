use super::*;
use nibiru_bft_types::proto::{types as pb, Message};
use serde::Deserialize;

#[derive(Deserialize)]
struct Vector {
    trusted: String,
    new: String,
    period_ms: u64,
    drift_ms: u64,
    now_ms: i64,
    numerator: i64,
    denominator: i64,
    want: String,
}

fn block(hex: &str) -> Result<LightBlock, VerifyError> {
    let bytes = hex::decode(hex).unwrap();
    let block = pb::LightBlock::decode(&bytes[..]).unwrap();
    Ok(LightBlock::try_from(block)?)
}

/// Random headers, and what Go's `light.Verify` said about them
/// (`testdata/golight`).
#[test]
fn agrees_with_go() {
    let vectors = include_str!("../testdata/vectors.json");
    let vectors: Vec<Vector> = serde_json::from_str(vectors).unwrap();
    for (i, v) in vectors.iter().enumerate() {
        let trusted = block(&v.trusted).unwrap();
        let trust_level = Fraction {
            numerator: v.numerator,
            denominator: v.denominator,
        };
        let result = block(&v.new).and_then(|new| {
            verify(
                &trusted,
                &new,
                Duration::from_millis(v.period_ms),
                trust_level,
                Duration::from_millis(v.drift_ms),
                Time::from_unix_nanos(v.now_ms * 1_000_000),
            )
        });
        let got = match &result {
            Ok(()) => "ok",
            Err(VerifyError::Expired) => "expired",
            Err(VerifyError::Untrusted { .. }) => "untrusted",
            Err(VerifyError::Invalid(_)) => "invalid",
        };
        assert_eq!(got, v.want, "vector {i}: {result:?}");
    }
    for want in ["ok", "expired", "untrusted", "invalid"] {
        assert!(vectors.iter().filter(|v| v.want == want).count() > 5);
    }
}
