//! Replays what Go did with each transaction. `testdata/gen` writes the file.

use base64::prelude::{Engine, BASE64_STANDARD};
use k256::ecdsa::signature::hazmat::PrehashVerifier;
use k256::ecdsa::{Signature as EcdsaSignature, VerifyingKey};
use nibiru_node_types::AnyMsg;
use serde::Deserialize;
use sha2::{Digest, Sha256};

use crate::address::eip55_bytes;
use crate::eth::{keccak, MSG_ETHEREUM_TX};
use crate::message::{duration, timestamp, Message, Val};
use crate::number::{parse_dec, parse_int};
use crate::schema::{schema, Custom, Field, Kind};
use crate::*;

#[derive(Deserialize)]
struct File {
    eth_chain: u64,
    txs: Vec<Vector>,
    eth: Vec<EthVector>,
    #[serde(default)]
    addresses: Vec<AddressText>,
    #[serde(default)]
    reads: Vec<Read>,
}

/// What Go's codec makes of one message.
#[derive(Deserialize)]
struct Read {
    #[serde(rename = "type")]
    ty: String,
    /// Base64, as sent.
    sent: String,
    /// Base64, encoded again by Go, or `None` when Go refuses it.
    go: Option<String>,
}

/// What Go's `AccAddressFromBech32` reads from a text, or `None`.
#[derive(Deserialize)]
struct AddressText {
    /// Base64, because some texts are not UTF-8.
    text: String,
    hex: Option<String>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Vector {
    name: String,
    tx: String,
    decode: String,
    basic: String,
    signers: String,
    payer: String,
    sigs: String,
    direct: String,
    aux: String,
    amino: String,
}

#[derive(Deserialize)]
struct EthVector {
    name: String,
    msg: String,
    default: String,
    zero_gas: String,
    #[serde(default)]
    hash: String,
    #[serde(default)]
    sender: String,
}

fn text(r: Result<String>) -> String {
    r.unwrap_or_else(|e| format!("{}/{}", e.codespace, e.code))
}

fn key_text(key: &PubKey) -> String {
    let named =
        |name: &str, key: &[u8]| format!("{name}.PubKey:{}", hex::encode(key));
    match key {
        PubKey::Secp256k1(k) => named("cosmos.crypto.secp256k1", k),
        PubKey::Secp256r1(k) => named("cosmos.crypto.secp256r1", k),
        PubKey::Ed25519(k) => named("cosmos.crypto.ed25519", k),
        PubKey::EthSecp256k1(k) => named("ethermint.crypto.v1.ethsecp256k1", k),
        PubKey::Multisig {
            threshold, keys, ..
        } => {
            let keys: Vec<_> = keys.iter().map(key_text).collect();
            format!("multi{threshold}({})", keys.join(","))
        }
        PubKey::Other(any) => any.type_url[1..].into(),
    }
}

fn signature_text(data: &SignatureData) -> String {
    match data {
        SignatureData::Single { mode, signature } => {
            let mode = match mode {
                SignMode::Direct => 1,
                SignMode::DirectAux => 3,
                SignMode::LegacyAminoJson => 127,
                SignMode::Other(n) => *n,
            };
            format!("single{mode}:{}", hex::encode(signature))
        }
        SignatureData::Multi {
            bit_array: b,
            signatures,
        } => {
            let parts: Vec<_> = signatures.iter().map(signature_text).collect();
            format!(
                "multi{}:{}({})",
                b.extra_bits_stored,
                hex::encode(&b.elems),
                parts.join(",")
            )
        }
    }
}

fn signatures_text(tx: &DecodedTx) -> Result<String> {
    let line = |s: Signature| {
        let key = s.public_key.as_ref().map_or("none".into(), key_text);
        let data = s.data.as_ref().map_or("none".into(), signature_text);
        format!("{key} {data} {}", s.sequence)
    };
    let lines: Vec<_> = tx.signatures()?.into_iter().map(line).collect();
    Ok(lines.join("\n"))
}

/// Compares text or hex, or the short hash the file holds instead.
fn compare(
    wrong: &mut Vec<String>,
    name: &str,
    what: &str,
    got: &[u8],
    want: &str,
) {
    let hashed = hex::encode(&keccak(got)[..8]);
    if got != want.as_bytes() && hashed != want && hex::encode(got) != want {
        let got = String::from_utf8_lossy(got);
        wrong.push(format!("{name}: {what}\n   got {got}\n  want {want}"));
    }
}

/// The random vectors and a sample of mainnet, or the file in TX_VECTORS.
fn load() -> Vec<File> {
    let parse = |text: &str| serde_json::from_str(text).unwrap();
    match std::env::var("TX_VECTORS") {
        Ok(path) => vec![parse(&std::fs::read_to_string(path).unwrap())],
        Err(_) => vec![
            parse(include_str!("../testdata/vectors.json")),
            parse(include_str!("../testdata/mainnet.json")),
        ],
    }
}

fn finish(total: usize, wrong: &[String]) {
    let shown = wrong
        .iter()
        .take(15)
        .cloned()
        .collect::<Vec<_>>()
        .join("\n");
    assert!(
        wrong.is_empty(),
        "{} differences in {total} vectors:\n{shown}",
        wrong.len()
    );
}

#[test]
fn transactions_match_go() {
    let files = load();
    let mut wrong = vec![];
    let txs = files.iter().flat_map(|f| &f.txs);
    for v in txs.clone() {
        let bytes = hex::decode(&v.tx).unwrap();
        let tx = match decode(&bytes) {
            Ok(tx) if v.decode.is_empty() => tx,
            r => {
                let got = r.map(|_| "ok".into());
                let shown = got
                    .as_ref()
                    .err()
                    .map_or(String::new(), |e: &TxError| e.msg.clone());
                let got = text(got);
                if got != v.decode {
                    wrong.push(format!(
                        "{}: decode {got} {shown}, want {:?}",
                        v.name, v.decode
                    ));
                }
                continue;
            }
        };
        let hexed =
            |s: Vec<Vec<u8>>| s.iter().map(hex::encode).collect::<Vec<_>>();
        let signers = tx.signers();
        let first = signers
            .as_ref()
            .ok()
            .and_then(|s| s.first())
            .filter(|s| !s.is_empty());
        // The generator makes the same choices from the same bytes.
        let zero = bytes.len() % 4 == 0;
        let key = tx.signer_infos.first().and_then(|i| i.public_key.clone());
        // `from_any` reads back what `to_any` writes.
        if let Some(key) = &key {
            assert_eq!(&PubKey::from_any(&key.to_any()).unwrap(), key);
        }
        let other = || PubKey::Secp256k1([&[2][..], &[0; 32]].concat());
        let signer = SignerData {
            address: to_bech32(first.map_or(&[0; 20], |s| s)),
            chain_id: "nibiru-<test>-1".into(),
            account_number: if zero { 0 } else { 7 },
            sequence: if zero { 0 } else { 9 },
            public_key: Some(key.unwrap_or_else(other)),
        };
        let sign = |mode| tx.sign_bytes(mode, &signer);
        let mut check = |what: &str, got: Result<Vec<u8>>, want: &str| {
            let got = got.unwrap_or_else(|e| {
                format!("{}/{}", e.codespace, e.code).into()
            });
            compare(&mut wrong, &v.name, what, &got, want);
        };
        check("basic", tx.validate_basic().map(|()| "ok".into()), &v.basic);
        check(
            "signers",
            signers
                .clone()
                .map(|s| format!("[{}]", hexed(s).join(",")).into()),
            &v.signers,
        );
        check(
            "payer",
            tx.fee_payer()
                .map(|p| format!("0x{}", hex::encode(p)).into()),
            &v.payer,
        );
        check(
            "signatures",
            signatures_text(&tx).map(String::into_bytes),
            &v.sigs,
        );
        check("direct", sign(SignMode::Direct), &v.direct);
        check("aux", sign(SignMode::DirectAux), &v.aux);
        check("amino", sign(SignMode::LegacyAminoJson), &v.amino);
    }
    finish(txs.count(), &wrong);
}

/// A message as text, without the zero values that Go's encoder leaves out or
/// adds. A pointer or oneof that was sent stays apart from an absent one.
fn plain(m: &Message) -> String {
    let show = |f: &Field, v: &Val| match (v, f.custom) {
        (Val::Msg(m), _) => plain(m),
        (Val::Bytes(b), Some(Custom::Int)) => {
            parse_int(b).unwrap_or_default().to_string()
        }
        (Val::Bytes(b), Some(Custom::Dec)) => {
            parse_dec(b).unwrap_or_else(|| "0.000000000000000000".into())
        }
        (Val::Bytes(b), Some(Custom::Time)) => {
            format!("{:?}", timestamp(b).unwrap())
        }
        (Val::Bytes(b), Some(Custom::Duration)) => {
            duration(b).unwrap().to_string()
        }
        (Val::Bytes(b), Some(Custom::Eip55)) => {
            hex::encode(eip55_bytes(b).unwrap())
        }
        (Val::Bytes(b), _) => hex::encode(b),
        (v, _) => format!("{v:?}"),
    };
    let mut out = String::new();
    for f in &m.ty.fields {
        let text = match m.fields.get(&f.num) {
            None => continue,
            Some(Val::List(l)) => {
                l.iter().map(|v| show(f, v) + ",").collect::<String>()
            }
            Some(v) => {
                let text = show(f, v);
                let zero = match f.custom {
                    Some(Custom::Int | Custom::Duration) => "0",
                    Some(Custom::Dec) => "0.000000000000000000",
                    Some(Custom::Time) => "(-62135596800, 0)",
                    Some(Custom::Eip55) => {
                        "0000000000000000000000000000000000000000"
                    }
                    _ if f.kind == Kind::Message => "{}",
                    _ if matches!(v, Val::Num(_)) => "Num(0)",
                    _ => "",
                };
                if text == zero && !f.pointer && f.oneof == 0 {
                    continue;
                }
                text
            }
        };
        out += &format!("{}:{text} ", f.num);
    }
    format!("{{{out}}}")
}

#[test]
fn canonical_matches_go() {
    let files = load();
    let reads: Vec<_> = files.iter().flat_map(|f| &f.reads).collect();
    let mut wrong = vec![];
    for v in &reads {
        let sent = BASE64_STANDARD.decode(&v.sent).unwrap();
        let read = |b: &[u8]| {
            plain(&Message::decode(schema().message(&v.ty), b, 0).unwrap())
        };
        let got = canonical(&v.ty, &sent).map(|b| {
            assert_eq!(canonical(&v.ty, &b).as_ref(), Ok(&b), "{}", v.ty);
            read(&b)
        });
        let go = v.go.as_ref().map(|b| BASE64_STANDARD.decode(b).unwrap());
        let want = go.map(|b| read(&b));
        if got.as_ref().ok() != want.as_ref() {
            wrong.push(format!(
                "{} {}\n   got {got:?}\n  want {want:?}",
                v.ty,
                hex::encode(sent)
            ));
        }
    }
    let read = reads.iter().filter(|v| v.go.is_some()).count();
    assert!(
        reads.is_empty() || read.min(reads.len() - read) > 50,
        "Go read {read} of {}",
        reads.len()
    );
    finish(reads.len(), &wrong);
}

#[test]
fn canonical_keeps_an_empty_field_that_was_sent() {
    let page = "cosmos.base.query.v1beta1.PageRequest";
    assert_eq!(canonical(page, &[10, 0, 16, 1]).unwrap(), [10, 0, 16, 1]);
    assert_eq!(canonical(page, &[16, 1]).unwrap(), [16, 1]);
    assert!(canonical("no.such.Type", &[]).is_err());
}

#[test]
fn addresses_match_go() {
    let files = load();
    let texts: Vec<_> = files.iter().flat_map(|f| &f.addresses).collect();
    let mut wrong = vec![];
    for v in &texts {
        let raw = BASE64_STANDARD.decode(&v.text).unwrap();
        let text = String::from_utf8_lossy(&raw);
        let got = from_bech32(&text).ok().map(hex::encode);
        if got != v.hex {
            wrong.push(format!("{text:?}: got {got:?}, want {:?}", v.hex));
        }
    }
    finish(texts.len(), &wrong);
}

#[test]
fn invalid_utf8_keeps_its_bytes() {
    let bad = b"a\xff\xc3b\xe2\x82";
    let file: File =
        serde_json::from_str(include_str!("../testdata/vectors.json")).unwrap();
    let tx = |name: &str| {
        let v = file.txs.iter().find(|v| v.name == name).unwrap();
        decode(&hex::decode(&v.tx).unwrap()).unwrap()
    };
    assert_eq!(tx("invalid UTF-8 memo").memo, bad);
    for name in ["invalid UTF-8 recipient", "invalid UTF-8 label"] {
        let value = &tx(name).messages[0].value;
        assert!(value.windows(bad.len()).any(|w| w == bad), "{name}");
    }
}

#[test]
fn ethereum_messages_match_go() {
    let files = load();
    let mut wrong = vec![];
    let pairs = files
        .iter()
        .flat_map(|f| f.eth.iter().map(|v| (f.eth_chain, v)));
    for (chain, v) in pairs.clone() {
        let value = hex::decode(&v.msg).unwrap();
        let msg = AnyMsg {
            type_url: MSG_ETHEREUM_TX.into(),
            value,
        };
        let msg = MsgEthereumTx::decode(&msg).unwrap();
        let mut check = |what: &str, got: Result<String>, want: &str| {
            compare(&mut wrong, &v.name, what, text(got).as_bytes(), want);
        };
        check(
            "default",
            msg.validate(GasKind::Default).map(|_| "ok".into()),
            &v.default,
        );
        check(
            "zero gas",
            msg.validate(GasKind::ZeroGas).map(|_| "ok".into()),
            &v.zero_gas,
        );
        // Go hashes nothing when an integer is negative; this crate refuses.
        if v.hash.is_empty() {
            assert!(msg.tx().is_err());
            continue;
        }
        let tx = msg.tx().unwrap();
        check("hash", Ok(format!("0x{}", hex::encode(tx.hash))), &v.hash);
        let sender = tx.sender(U256::from(chain));
        check(
            "sender",
            sender.map(|a| format!("0x{}", hex::encode(a))),
            &v.sender,
        );
    }
    finish(pairs.count(), &wrong);
}

#[derive(Deserialize)]
struct Signed {
    chain_id: String,
    eth_chain: u64,
    cosmos: Vec<SignedTx>,
    eth: Vec<RecordedEth>,
}

#[derive(Deserialize)]
struct SignedTx {
    name: String,
    tx: String,
    /// Account number of each signer, from the chain.
    accounts: Vec<u64>,
}

/// Hash and sender from the events of the block.
#[derive(Deserialize)]
struct RecordedEth {
    name: String,
    msg: String,
    hash: String,
    sender: String,
}

/// Mainnet transactions with chain records, or the file in TX_SIGNED.
fn load_signed() -> Signed {
    let text = match std::env::var("TX_SIGNED") {
        Ok(path) => std::fs::read_to_string(path).unwrap(),
        Err(_) => include_str!("../testdata/mainnet_signed.json").into(),
    };
    serde_json::from_str(&text).unwrap()
}

fn verifies(
    tx: &DecodedTx,
    signer: &SignerData,
    key: &PubKey,
    data: &SignatureData,
) -> bool {
    match (key, data) {
        (
            PubKey::Multisig {
                threshold, keys, ..
            },
            SignatureData::Multi {
                bit_array,
                signatures,
            },
        ) => {
            let set = |i: &usize| bit_array.elems[i / 8] >> (7 - i % 8) & 1 == 1;
            let signed: Vec<_> = (0..keys.len()).filter(set).collect();
            signed.len() >= *threshold as usize
                && signed.len() == signatures.len()
                && signed
                    .iter()
                    .zip(signatures)
                    .all(|(i, s)| verifies(tx, signer, &keys[*i], s))
        }
        (_, SignatureData::Single { mode, signature }) => {
            let message = tx.sign_bytes(*mode, signer).unwrap();
            let (key, hash): (_, [u8; 32]) = match key {
                PubKey::Secp256k1(k) => (k, Sha256::digest(&message).into()),
                PubKey::EthSecp256k1(k) => (k, keccak(&message)),
                _ => panic!("no check for {key:?}"),
            };
            let key = VerifyingKey::from_sec1_bytes(key).unwrap();
            let signature = EcdsaSignature::from_slice(&signature[..64]);
            key.verify_prehash(&hash, &signature.unwrap()).is_ok()
        }
        _ => false,
    }
}

#[test]
fn mainnet_signatures_verify() {
    let file = load_signed();
    let mut wrong = vec![];
    for v in &file.cosmos {
        let tx = decode(&BASE64_STANDARD.decode(&v.tx).unwrap()).unwrap();
        let (signers, signatures) = (tx.signers().unwrap(), tx.signatures());
        let signatures = signatures.unwrap();
        assert_eq!(signers.len(), signatures.len(), "{}", v.name);
        assert_eq!(signers.len(), v.accounts.len(), "{}", v.name);
        for ((address, s), number) in
            signers.iter().zip(signatures).zip(&v.accounts)
        {
            let key = s.public_key.unwrap();
            let data = s.data.unwrap();
            let mut signer = SignerData {
                address: to_bech32(address),
                chain_id: file.chain_id.clone(),
                account_number: *number,
                sequence: s.sequence,
                public_key: Some(key.clone()),
            };
            if !verifies(&tx, &signer, &key, &data) {
                wrong.push(format!("{}: signature does not verify", v.name));
            }
            signer.account_number += 1;
            if verifies(&tx, &signer, &key, &data) {
                wrong.push(format!("{}: any account verifies", v.name));
            }
        }
    }
    finish(file.cosmos.len(), &wrong);
}

#[test]
fn mainnet_records_the_same_ethereum_senders() {
    let file = load_signed();
    let mut wrong = vec![];
    for v in &file.eth {
        let msg = AnyMsg {
            type_url: MSG_ETHEREUM_TX.into(),
            value: hex::decode(&v.msg).unwrap(),
        };
        let tx = MsgEthereumTx::decode(&msg).unwrap().tx().unwrap();
        let sender = tx.sender(U256::from(file.eth_chain)).unwrap();
        let got = (hex::encode(tx.hash), hex::encode(sender));
        if (format!("0x{}", got.0), format!("0x{}", got.1))
            != (v.hash.clone(), v.sender.clone())
        {
            wrong.push(format!("{}: {got:?}", v.name));
        }
    }
    finish(file.eth.len(), &wrong);
}
