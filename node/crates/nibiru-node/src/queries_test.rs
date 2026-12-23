//! Compares every answer in `testdata/queries.json` with the Go node's, from the
//! same state. `testdata/queries/main.go` records the file.

use std::collections::BTreeMap;
use std::io::Read;

use base64::{engine::general_purpose::STANDARD, Engine};
use flate2::read::GzDecoder;
use nibiru_node_store::{store_key, FlatStore};
use nibiru_node_types::{Batch, KvRead, KvWrite, MemStore, StateStore};
use nibiru_node_wasm_host::{self as wasm, keys};
use serde::Deserialize;
use sha2::{Digest, Sha256};

use crate::messages::parse_address;
use crate::queries::{
    answer, as_go_reports, check_account_request, request, ListRequest,
};
use crate::{modules::Modules, queries_wasm, Error, STORES};

#[derive(Deserialize)]
struct Block {
    height: i64,
    state: BTreeMap<String, String>,
    answers: Vec<Answer>,
}

#[derive(Deserialize)]
#[serde(default)]
#[derive(Default)]
struct Answer {
    path: String,
    about: String,
    data: String,
    value: String,
    sha256: String,
    codespace: String,
    code: u32,
    log: String,
}

fn b64(text: &str) -> Vec<u8> {
    STANDARD.decode(text).unwrap()
}

/// Runs `test` on a store that holds `records`.
fn with_state(records: Batch, test: impl FnOnce(&dyn KvRead)) {
    let dir = tempfile::tempdir().unwrap();
    let store = FlatStore::open(dir.path().join("state"), &STORES).unwrap();
    store.commit(1, records).unwrap();
    test(&store.at(1).unwrap());
}

/// Bech32 libraries word their errors differently, so of those only the part
/// that says which error it is counts.
fn comparable(log: &str) -> &str {
    log.split("decoding bech32 failed").next().unwrap()
}

/// What differs from Go, or nothing.
fn difference(view: &dyn KvRead, go: &Answer) -> Option<String> {
    let ours = answer(view, &go.path, &b64(&go.data)).map_err(as_go_reports);
    match ours {
        Ok(Some(value)) if go.code == 0 => {
            let same = if go.sha256.is_empty() {
                value == b64(&go.value)
            } else {
                hex::encode(Sha256::digest(&value)) == go.sha256
            };
            (!same).then(|| {
                format!("ours {}\n  go   {}", STANDARD.encode(&value), go.value)
            })
        }
        Err(Error::Abci {
            codespace,
            code,
            log,
        }) => {
            let same = codespace == go.codespace
                && code == go.code
                && comparable(&log) == comparable(&go.log);
            (!same).then(|| {
                format!(
                    "ours {codespace} {code} {log}\n  go   {} {} {}",
                    go.codespace, go.code, go.log
                )
            })
        }
        ours => Some(format!("ours {ours:?}\n  go   {} {}", go.code, go.log)),
    }
}

#[test]
fn queries_match_go() {
    let blocks: Vec<Block> =
        serde_json::from_str(include_str!("../testdata/queries.json")).unwrap();
    let mut wrong = vec![];
    for block in blocks {
        let state = block.state.iter().map(|(name, value)| {
            let (store, key) = name.split_once('/').unwrap();
            (store_key(store, &b64(key)), Some(b64(value)))
        });
        with_state(state.collect(), |view| {
            for go in &block.answers {
                if let Some(text) = difference(view, go) {
                    let (height, path) = (block.height, &go.path);
                    wrong
                        .push(format!("{height} {path} {}\n  {text}", go.about));
                }
            }
        });
    }
    assert!(
        wrong.is_empty(),
        "{} differ\n{}",
        wrong.len(),
        wrong.join("\n")
    );
}

/// The record and the answer come from a Go app with the x-sudo contract, which
/// the chain behind `queries.json` does not have.
#[test]
fn zero_gas_actors_come_from_the_sudo_contract() {
    const RECORD: &str = r#"{"senders":["nibi1zaavvzxez0elundtn32qnk9lkm8kmcsz44g7xl"],"contracts":["nibi1ah8gqrtjllhc5ld4rxgl4uglvwl93ag0sh6e6v"],"always_zero_gas_contracts":["0x000000000000000000000000000000000000dEaD"]}"#;
    const ANSWER: &str = "0a86010a2b6e696269317a616176767a78657a30656c756e64746e3332716e6b396c6b6d386b6d63737a34346737786c122b6e69626931616838677172746a6c6c6863356c64347278676c3475676c76776c39336167307368366536761a2a307830303030303030303030303030303030303030303030303030303030303030303030303064456144";
    let ask = |record: &[u8]| {
        let contract = [7; 32];
        let key = [&keys::contract_store(&contract)[..], b"zero_gas_actors"];
        let state = [
            (keys::x_contract("x/sudo"), Some(contract.to_vec())),
            (key.concat(), Some(record.to_vec())),
        ];
        let mut value = None;
        with_state(state.into(), |view| {
            let path = "/nibiru.sudo.v1.Query/QueryZeroGasActors";
            value = answer(view, path, b"").unwrap();
        });
        value.unwrap()
    };
    assert_eq!(hex::encode(ask(RECORD.as_bytes())), ANSWER);
    // As in Go, a corrupt record means no actors.
    assert_eq!(ask(b"{"), [0x0a, 0]);
}

/// The texts and results of node/crates/tx/testdata/gen/address.go, which asks
/// Go's `AccAddressFromBech32`.
#[test]
fn addresses_are_read_as_go_reads_them() {
    #[derive(Deserialize)]
    struct Text {
        text: String,
        hex: Option<String>,
    }
    let file = include_str!("../testdata/addresses.json");
    let texts: Vec<Text> = serde_json::from_str(file).unwrap();
    assert!(texts.iter().any(|t| t.hex.is_some()));
    for Text { text, hex } in texts {
        // A request with a text that is not UTF-8 is refused before this.
        if let Ok(text) = String::from_utf8(b64(&text)) {
            let ours = parse_address(&text, "nibi").ok().map(hex::encode);
            assert_eq!(ours, hex, "{text}");
        }
    }
}

/// Codes and texts that a Go node gave for these requests.
#[test]
fn a_wrong_account_request_is_the_clients_error() {
    let field = |tag: u8, text: &str| {
        [&[tag << 3 | 2, text.len() as u8], text.as_bytes()].concat()
    };
    let account = "/cosmos.auth.v1beta1.Query/Account";
    let balance = "/cosmos.bank.v1beta1.Query/Balance";
    let all = "/cosmos.bank.v1beta1.Query/AllBalances";
    let refused = "rpc error: code = InvalidArgument desc = ";
    let empty =
        format!("{refused}invalid address: empty address string is not allowed");
    for (path, data, text) in [
        (account, vec![], format!("{refused}Address cannot be empty")),
        (account, field(1, "x"), "decoding bech32 failed: ".into()),
        (balance, field(1, "x"), format!("{refused}invalid denom: ")),
        (balance, field(2, "uusdc"), empty.clone()),
        (all, vec![], empty),
    ] {
        match check_account_request(path, &data).unwrap_err() {
            crate::Error::Abci {
                codespace,
                code,
                log,
            } => {
                assert_eq!((&codespace[..], code), ("sdk", 18), "{log}");
                assert!(log.starts_with(&text), "{log}");
            }
            other => panic!("{other:?}"),
        }
    }
    let gov = "nibi10d07y265gmmuvt4z0w9aw880jnsr700jd8hulq";
    check_account_request(all, &field(1, gov)).unwrap();
    // A page with a limit of 200, which is no text.
    let supply = "/cosmos.bank.v1beta1.Query/TotalSupply";
    check_account_request(supply, &[10, 3, 24, 200, 1]).unwrap();
}

/// Go reads a number of more than 64 bits and drops the rest, and it skips
/// fields that it does not know.
#[test]
fn requests_are_read_as_go_reads_them() {
    let path = "/cosmos.bank.v1beta1.Query/DenomsMetadata";
    let limit = [&[24][..], &[0x85], &[0x80; 8], &[0x7e]].concat();
    let page = [&[10, limit.len() as u8][..], &limit, &[0x78, 1]].concat();
    let read: ListRequest = request(path, &page).unwrap();
    assert_eq!(read.pagination.unwrap().limit, 5);
    match request::<ListRequest>(path, &[10, 9]).unwrap_err() {
        crate::Error::Abci {
            codespace, code, ..
        } => {
            assert_eq!((&codespace[..], code), ("sdk", 18));
        }
        other => panic!("{other:?}"),
    }
}

/// Go's record of a code, the hash of its answer with the Wasm bytes, and its
/// refusals. They come from the localnet of node/crates/replay/export/chains.
#[test]
fn a_code_comes_with_its_bytes_as_in_go() {
    const RECORD: &str = "0a204c974915558d13e76f9504de7636cd7b9f6b941884c3086c31a2a827750c70f8122b6e69626931716c73343235647775346a393630747333716765747977633036656361786b3264776a6a666c2a020801";
    const ANSWER: &str =
        "658ccfe5107a8813a9251335d637df140e2c4d5927aa34209e76d788db958882";
    let dir = tempfile::tempdir().unwrap();
    let config = wasm::Config {
        dir: dir.path().into(),
        memory_cache_mib: 1,
        authority: String::new(),
    };
    let modules = Modules::new(config, vec![]).unwrap();
    let archive = include_bytes!("../../../../x/epochs/x_epochs.wasm.gz");
    let mut code = vec![];
    GzDecoder::new(&archive[..]).read_to_end(&mut code).unwrap();
    modules.wasm.restore_code(&code).unwrap();
    let mut store = MemStore::default();
    let record = hex::decode(RECORD).unwrap();
    store.set(&keys::code(4), &record).unwrap();
    let ask = |request: &[u8]| {
        let path = "/cosmwasm.wasm.v1.Query/Code";
        queries_wasm::code(&store, &modules.wasm, path, request)
            .map_err(as_go_reports)
    };

    let answer = ask(&[8, 4]).unwrap();
    assert_eq!(hex::encode(Sha256::digest(answer)), ANSWER);
    for (request, text) in [
        (&[8, 11][..], "code id 11: no such code: unknown request"),
        (&[], "code id: invalid: unknown request"),
    ] {
        let Err(Error::Abci {
            codespace,
            code,
            log,
        }) = ask(request)
        else {
            panic!("{request:?} is not refused");
        };
        assert_eq!((&codespace[..], code, &log[..]), ("sdk", 6, text));
    }
}
