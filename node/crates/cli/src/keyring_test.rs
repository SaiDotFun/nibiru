use serde_json::Value;

use super::*;
use crate::io::Io;

/// Runs `test` with these lines as the user's input.
fn with_io<T>(input: &str, test: impl FnOnce(&mut Io) -> T) -> T {
    let (mut out, mut err) = (vec![], vec![]);
    test(&mut Io { input: &mut input.as_bytes(), out: &mut out, err: &mut err, terminal: false })
}

#[test]
fn reads_and_converts_records_of_old_versions() {
    let path = concat!(env!("CARGO_MANIFEST_DIR"), "/testdata/vectors.json");
    let vectors: Value = serde_json::from_str(&std::fs::read_to_string(path).unwrap()).unwrap();
    for case in vectors["records"].as_array().expect("a list") {
        let kind = case["kind"].as_str().unwrap();
        let dir = tempfile::tempdir().unwrap();
        let mut keyring = Keyring::open("test", dir.path()).unwrap();
        let old = hex::decode(case["bytes"].as_str().unwrap()).unwrap();
        with_io("", |io| {
            keyring.set(&info_entry("old"), old.clone(), io).unwrap();
            let record = keyring.key("old", io).unwrap();
            assert_eq!(hex::encode(address(&record).unwrap()), case["address"], "{kind}");
            let item = match record.item.as_ref().unwrap() {
                record::Item::Local(_) => "local",
                record::Item::Ledger(_) => "ledger",
                record::Item::Multi(_) => "multi",
                record::Item::Offline(_) => "offline",
            };
            assert_eq!(item, kind);
            if let Some(private) = case["private"].as_str() {
                assert_eq!(hex::encode(private_key(&record).unwrap().bytes()), private);
            }
            // The file now has the current form, with the same content.
            let new = keyring.get(&info_entry("old"), io).unwrap().unwrap();
            assert_ne!(new, old);
            assert_eq!(current_record(&new), Some(record));
        });
    }
}

#[test]
fn a_wrong_password_reads_nothing() {
    let dir = tempfile::tempdir().unwrap();
    let key = PrivateKey::new(&[7; 32], false).unwrap();
    let mut keyring = Keyring::open("file", dir.path()).unwrap();
    with_io("right-password\nright-password\n", |io| {
        keyring.save_private("k", &key, io).unwrap();
    });
    let mut keyring = Keyring::open("file", dir.path()).unwrap();
    assert!(with_io("wrong-password\n", |io| keyring.key("k", io)).is_err());
    let mut keyring = Keyring::open("file", dir.path()).unwrap();
    let record = with_io("right-password\n", |io| keyring.key("k", io)).unwrap();
    assert_eq!(private_key(&record).unwrap().bytes(), key.bytes());
}

#[test]
fn an_exported_key_needs_its_passphrase() {
    let dir = tempfile::tempdir().unwrap();
    let mut keyring = Keyring::open("test", dir.path()).unwrap();
    with_io("", |io| {
        let key = PrivateKey::new(&[7; 32], false).unwrap();
        keyring.save_private("k", &key, io).unwrap();
        let armor = keyring.export("k", "passphrase", io).unwrap();
        assert!(keyring.import("k", &armor, "passphrase", io).is_err(), "the name is taken");
        keyring.delete("k", io).unwrap();
        assert!(keyring.import("l", &armor, "other-one", io).is_err());
        keyring.import("l", &armor, "passphrase", io).unwrap();
        let record = keyring.key("l", io).unwrap();
        assert_eq!(private_key(&record).unwrap().bytes(), key.bytes());
    });
}

#[test]
fn only_the_owner_can_read_the_files() {
    use std::os::unix::fs::PermissionsExt;
    let home = tempfile::tempdir().unwrap();
    // Neither directory exists yet.
    let home = home.path().join("new");
    let key = PrivateKey::new(&[7; 32], false).unwrap();
    with_io("right-password\nright-password\n", |io| {
        Keyring::open("file", &home).unwrap().save_private("k", &key, io).unwrap();
    });
    let mode = |path: &Path| std::fs::metadata(path).unwrap().permissions().mode() & 0o777;
    let dir = home.join("keyring-file");
    assert_eq!((mode(&home), mode(&dir)), (0o700, 0o700));
    let files: Vec<_> = std::fs::read_dir(&dir).unwrap().map(|f| f.unwrap().path()).collect();
    assert_eq!(files.len(), 3, "the key, its address and the hash: {files:?}");
    assert!(files.iter().all(|f| mode(f) == 0o600));
}
