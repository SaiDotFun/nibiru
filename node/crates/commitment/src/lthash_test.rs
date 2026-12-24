use std::collections::BTreeMap;

use serde::Deserialize;

use super::*;

#[derive(Deserialize)]
struct Vectors {
    record_prefix: String,
    empty_checksum: String,
    records: Vec<RecordVector>,
    cases: Vec<Case>,
}
#[derive(Deserialize)]
struct RecordVector {
    name: String,
    store: String,
    key: String,
    value: String,
    first_32_bytes: String,
    checksum: String,
}
#[derive(Deserialize)]
struct Case {
    name: String,
    blocks: Vec<Block>,
}
#[derive(Deserialize)]
struct Block {
    stores: Vec<StoreBlock>,
}
#[derive(Deserialize)]
struct StoreBlock {
    store: String,
    changes: Vec<ChangeVector>,
    checksum: String,
}
#[derive(Deserialize)]
struct ChangeVector {
    key: String,
    old: Option<String>,
    new: Option<String>,
}

fn vectors() -> Vectors {
    serde_json::from_str(include_str!(
        "../../../../lib/cosmos-sdk/store/flat/lthash/testdata/vectors.json"
    ))
    .unwrap()
}

fn unhex(s: &str) -> Vec<u8> {
    hex::decode(s).unwrap()
}

#[test]
fn records_match_the_go_vectors() {
    let v = vectors();
    assert_eq!(v.record_prefix.as_bytes(), PREFIX);
    assert_eq!(hex::encode(Summary::default().checksum()), v.empty_checksum);
    assert_eq!(v.records.len(), 10);
    for r in v.records {
        let mut sum = Summary::default();
        sum.add(&r.store, &unhex(&r.key), &unhex(&r.value));
        let bytes = sum.to_bytes();
        assert_eq!(hex::encode(&bytes[..32]), r.first_32_bytes, "{}", r.name);
        assert_eq!(hex::encode(sum.checksum()), r.checksum, "{}", r.name);
        assert_eq!(Summary::from_bytes(&bytes), sum);
    }
}

#[test]
fn blocks_match_the_go_vectors() {
    let v = vectors();
    assert_eq!(v.cases.len(), 5);
    for case in v.cases {
        let mut sums: BTreeMap<String, Summary> = BTreeMap::new();
        for block in case.blocks {
            for s in block.stores {
                let changes: Vec<Change> = s
                    .changes
                    .iter()
                    .map(|c| Change {
                        key: unhex(&c.key),
                        old: c.old.as_deref().map(unhex),
                        new: c.new.as_deref().map(unhex),
                    })
                    .collect();
                let sum = sums.entry(s.store.clone()).or_default();
                sum.apply(&s.store, &changes);
                assert_eq!(
                    hex::encode(sum.checksum()),
                    s.checksum,
                    "{}",
                    case.name
                );
            }
        }
    }
}

#[test]
fn threads_do_not_change_the_result() {
    let changes: Vec<Change> = (0..1000u32)
        .map(|i| Change {
            key: i.to_be_bytes().to_vec(),
            old: (i % 3 != 0).then(|| vec![1; i as usize % 90]),
            new: (i % 5 != 0).then(|| vec![2; i as usize % 70]),
        })
        .collect();
    let mut serial = Summary::default();
    serial.apply_serial("bank", &changes);
    let mut threaded = Summary::default();
    threaded.apply("bank", &changes);
    assert_eq!(serial, threaded);
}

#[test]
fn a_builder_adds_every_record_once_and_in_order() {
    let mut want = Summary::default();
    let mut builder = Builder::new("bank");
    // Enough for a full batch and a rest.
    for i in 0..3000u32 {
        let (key, value) = (i.to_be_bytes().to_vec(), vec![3; i as usize % 40]);
        want.add("bank", &key, &value);
        builder.add(key.clone(), value).unwrap();
        // Also right after a batch was hashed.
        assert!(builder.add(key, vec![]).is_err());
    }
    assert!(builder.add(vec![], vec![]).is_err());
    assert_eq!(builder.finish(), want);
}
