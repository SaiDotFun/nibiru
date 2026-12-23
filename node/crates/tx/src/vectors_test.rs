//! Replays what Go did with each transaction. `testdata/gen` writes the file.

use nibiru_node_types::AnyMsg;
use serde::Deserialize;

use crate::eth::{keccak, MSG_ETHEREUM_TX};
use crate::*;

#[derive(Deserialize)]
struct File {
    eth_chain: u64,
    txs: Vec<Vector>,
    eth: Vec<EthVector>,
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
        PubKey::Multisig { threshold, keys } => {
            let keys: Vec<_> = keys.iter().map(key_text).collect();
            format!("multi{threshold}({})", keys.join(","))
        }
        PubKey::Other { type_url } => type_url[1..].into(),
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
        let tx = match decode(&hex::decode(&v.tx).unwrap()) {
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
        let signer = SignerData {
            address: to_bech32(first.map_or(&[0; 20], |s| s)),
            chain_id: "nibiru-<test>-1".into(),
            account_number: 7,
            sequence: 9,
            public_key: Some(PubKey::Secp256k1([&[2][..], &[0; 32]].concat())),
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
