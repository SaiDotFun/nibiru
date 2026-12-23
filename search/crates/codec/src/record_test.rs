use super::*;
use proptest::{collection::vec, prelude::*};

/// Short names repeat often, as they do on chain. Long text crosses the limit
/// for shared strings.
fn text() -> impl Strategy<Value = String> {
    prop_oneof![4 => "[ab]{0,2}", 1 => ".{0,40}", 1 => "[a-c]{126,131}"]
}

fn events() -> impl Strategy<Value = Vec<Event>> {
    let attribute = (text(), text(), prop::bool::weighted(0.8))
        .prop_map(|(key, value, index)| Attribute { key, value, index });
    let event = (text(), vec(attribute, 0..6))
        .prop_map(|(kind, attributes)| Event { kind, attributes });
    vec(event, 0..6)
}

prop_compose! {
    fn tx()(
        (index, hash, code) in any::<(u32, [u8; 32], u32)>(),
        (bytes, data) in any::<(Vec<u8>, Vec<u8>)>(),
        (codespace, log, info) in (text(), text(), text()),
        (gas_wanted, gas_used) in any::<(i64, i64)>(),
        events in events(),
    ) -> TxRecord {
        TxRecord {
            index, hash, bytes, code, codespace, data, log, info,
            gas_wanted, gas_used, events,
        }
    }
}

prop_compose! {
    fn block()(
        (height, time_unix_nanos) in any::<(u64, i64)>(),
        (hash, parent_hash) in any::<([u8; 32], [u8; 32])>(),
        chain_id in text(),
        txs in vec(tx(), 0..4),
        block_events in events(),
    ) -> BlockRecord {
        BlockRecord {
            chain_id, height, time_unix_nanos, hash, parent_hash, txs, block_events,
        }
    }
}

proptest! {
    #[test]
    fn round_trip(b in block()) {
        prop_assert_eq!(&decode_block(&encode_block(&b)).unwrap(), &b);
        let head = decode_head(&encode_head(&b)).unwrap();
        prop_assert_eq!(head.tx_count as usize, b.txs.len());
        let txs = b.txs.iter().map(|t| decode_tx(&encode_tx(t)).unwrap()).collect();
        prop_assert_eq!(head.into_block(txs), b);
    }

    #[test]
    fn every_prefix_and_extra_byte_is_an_error(t in tx()) {
        for mut bytes in [plain_tx(&t), encode_tx(&t)] {
            prop_assert_eq!(decode_tx(&bytes).as_ref(), Ok(&t));
            for n in 0..bytes.len() {
                prop_assert!(decode_tx(&bytes[..n]).is_err());
            }
            bytes.push(0);
            prop_assert!(decode_tx(&bytes).is_err());
        }
    }

    #[test]
    fn random_bytes_never_panic(mut bytes in vec(any::<u8>(), 0..400)) {
        let _ = (decode_tx(&bytes), decode_head(&bytes), decode_block(&bytes));
        for version in [1, 2] {
            if let Some(b) = bytes.first_mut() { *b = version }
            let _ = (decode_tx(&bytes), decode_head(&bytes), decode_block(&bytes));
        }
    }

    #[test]
    fn damaged_records_never_panic(
        b in block(),
        damage in vec(any::<(prop::sample::Index, u8)>(), 1..8),
    ) {
        for mut bytes in [plain_head(&b), encode_head(&b), encode_block(&b)] {
            for (at, v) in &damage {
                let at = at.index(bytes.len());
                bytes[at] = *v;
            }
            let _ = (decode_head(&bytes), decode_block(&bytes));
        }
    }
}

fn sample() -> TxRecord {
    let a = |key: &str, value: &str, index| Attribute {
        key: key.into(),
        value: value.into(),
        index,
    };
    TxRecord {
        index: 1,
        hash: [7; 32],
        bytes: vec![1, 2],
        code: 300,
        codespace: "sdk".into(),
        data: vec![],
        log: "".into(),
        info: "".into(),
        gas_wanted: -1,
        gas_used: 64,
        events: vec![
            Event { kind: "tx".into(), attributes: vec![a("fee", "1", true)] },
            Event { kind: "tx".into(), attributes: vec![a("fee", "1", false)] },
        ],
    }
}

/// Stored rows must stay readable. If this changes, add a new version.
#[test]
fn version_1_bytes() {
    let mut want = vec![1];
    want.extend([7; 32]);
    want.extend([1, 0xac, 2, 1, 0x80, 1, 2, 1, 2, 0]);
    want.extend(b"\x06sdk\x00\x03\x02");
    want.extend(b"\x04tx\x03\x06fee\x021");
    want.extend(b"\x05\x02\x07\x09\x00");
    assert_eq!(plain_tx(&sample()), want);
    assert_eq!(decode_tx(&want).unwrap(), sample());
    want[0] = 3;
    assert_eq!(decode_tx(&want), Err(DecodeError::Version(3)));
}

#[test]
fn huge_counts_fail_without_allocating() {
    let mut w = Writer::new(VERSION);
    w.out.extend([0; 64]);
    for _ in 0..4 {
        w.uint(0);
    }
    w.uint(u64::MAX);
    assert_eq!(decode_head(&w.out), Err(DecodeError::Truncated));

    let mut w = Writer::new(VERSION);
    w.uint(u64::MAX);
    assert_eq!(decode_block(&w.out), Err(DecodeError::Truncated));
}
