//! Runs `x-bank` and this contract side by side. They share their logic, so
//! any difference comes from the stored records.

use bech32::{ToBase32, Variant};
use nibiru_std::cw::testing::{mock_dependencies, mock_env, mock_info};
use nibiru_std::cw::{Order, Response, Storage, Uint256};
use serde_json::{json, Value};

use crate::state::{self, Account, NIBI, WEI_PER_UNIBI};

pub type Records = Vec<(Vec<u8>, Vec<u8>)>;

/// Calls one entry point of both contracts and returns both results.
macro_rules! both {
    ($bank:expr, $entry:ident, $msg:expr $(, $info:expr)?) => {{
        let msg = $msg.to_string();
        let old = x_bank::contract::$entry(
            $bank.old.as_mut(), mock_env(), $($info,)?
            serde_json::from_str(&msg).unwrap(),
        );
        let new = crate::contract::$entry(
            $bank.new.as_mut(), mock_env(), $($info,)?
            serde_json::from_str(&msg).unwrap(),
        );
        (old.map_err(|e| e.to_string()), new.map_err(|e| e.to_string()))
    }};
}

pub type Deps = nibiru_std::cw::OwnedDeps<
    nibiru_std::cw::MemoryStorage,
    nibiru_std::cw::testing::MockApi,
    nibiru_std::cw::testing::MockQuerier,
>;

struct Bank {
    old: Deps,
    new: Deps,
}

impl Bank {
    fn new(genesis: Value) -> Self {
        let mut bank = Self {
            old: mock_dependencies(),
            new: mock_dependencies(),
        };
        let msg = json!({
            "policy": {
                "authority": address(99),
                "default_send_enabled": true,
                "send_enabled": {"frozen": false},
                "blocked": [address(98)],
            },
            "minters": [{
                "name": "mint",
                "minter": {
                    "account": address(97), "denoms": ["*"],
                    "mint": true, "burn": true,
                },
            }],
            "genesis": genesis,
        });
        let (old, new) =
            both!(bank, instantiate, msg, mock_info(&address(1), &[]));
        assert_eq!(old, new);
        new.unwrap();
        bank
    }

    /// Runs a host call. As on chain, a failed call writes nothing.
    fn sudo(&mut self, msg: Value) -> Result<Response, String> {
        let before = [records(&self.old), records(&self.new)];
        let (old, new) = both!(self, sudo, msg);
        assert_eq!(old, new, "{msg}");
        if new.is_err() {
            for (deps, before) in
                [&mut self.old, &mut self.new].into_iter().zip(before)
            {
                *deps = mock_dependencies();
                for (key, value) in before {
                    deps.storage.set(&key, &value);
                }
            }
        }
        new
    }

    /// Asks both contracts and returns both answers.
    fn ask(&self, msg: &Value) -> [Value; 2] {
        let text = msg.to_string();
        let old = x_bank::query::query(
            self.old.as_ref(),
            mock_env(),
            serde_json::from_str(&text).unwrap(),
        );
        let new = crate::query::query(
            self.new.as_ref(),
            mock_env(),
            serde_json::from_str(&text).unwrap(),
        );
        [old.unwrap(), new.unwrap()]
            .map(|answer| serde_json::from_slice(&answer).unwrap())
    }

    fn query(&self, msg: Value) -> Value {
        let [old, new] = self.ask(&msg);
        assert_eq!(old, new, "{msg}");
        new
    }

    /// Reads a list in pages of three from each contract, and requires the
    /// pages to add up to the whole list and both lists to hold the same.
    fn same_entries(&self, name: &str, args: Value) {
        let whole = self.ask(&json!({ name: args }));
        let sorted = [0, 1].map(|design| {
            let mut paged: Vec<Value> = vec![];
            loop {
                let mut args = args.clone();
                args["limit"] = json!(3);
                if let Some(last) = paged.last() {
                    args["start_after"] = last["address"].clone();
                }
                let answers = self.ask(&json!({ name: args }));
                let page = answers[design].as_array().unwrap();
                if page.is_empty() {
                    break;
                }
                paged.extend(page.iter().cloned());
            }
            assert!(paged.len() > 3);
            assert_eq!(whole[design], json!(paged), "{name}");
            paged.sort_by_key(|entry| entry["address"].to_string());
            paged
        });
        assert_eq!(sorted[0], sorted[1], "{name}");
    }
}

pub fn records(deps: &Deps) -> Records {
    deps.storage.range(None, None, Order::Ascending).collect()
}

/// Twenty bytes for ordinary accounts, 32 for every fourth, as contracts have.
fn address(n: u8) -> String {
    let raw = vec![n.wrapping_mul(37); if n % 4 == 0 { 32 } else { 20 }];
    bech32::encode("nibi", raw.to_base32(), Variant::Bech32).unwrap()
}

const DENOMS: [&str; 4] =
    ["erc20/0xABCDEF0123", "ibc/A1B2", "tf/nibi1x/ampNIBI", NIBI];

fn metadata() -> Value {
    json!({
        "description": "A \"quoted\" <b>bold</b> & é\u{2028}\n\u{1} name",
        "denom_units": [
            {"denom": NIBI, "exponent": 0, "aliases": []},
            {"denom": "NIBI", "exponent": 6, "aliases": ["nibi", "Nibi"]},
        ],
        "base": NIBI, "display": "NIBI", "name": "Nibiru",
        "symbol": "NIBI", "uri": "", "uri_hash": "",
    })
}

/// A bank after 3,000 seeded operations of every kind.
fn used_bank() -> Bank {
    let mut bank = Bank::new(json!({
        "balances": (0..8).map(|n| json!({
            "address": address(n),
            "coins": DENOMS.map(|denom| {
                json!({"denom": denom, "amount": "1000"})
            }),
        })).collect::<Vec<_>>(),
        "supply": [], "metadata": [metadata()], "wei": [],
    }));
    let mut seed = 7u64;
    let mut pick = |below: u64| {
        seed = seed
            .wrapping_mul(6364136223846793005)
            .wrapping_add(1442695040888963407);
        (seed >> 33) % below
    };
    let (mut passed, mut failed) = (0, 0);
    for _ in 0..3000 {
        let from = address(pick(8) as u8);
        let to = address(pick(8) as u8);
        let coins = json!([{
            "denom": DENOMS[pick(4) as usize],
            "amount": pick(1200).max(1).to_string(),
        }]);
        let nibi = json!([{"denom": NIBI, "amount": "5"}]);
        // Often crosses a unibi in either direction.
        let wei = (pick(3) * WEI_PER_UNIBI + pick(WEI_PER_UNIBI)).to_string();
        let msg = match pick(9) {
            0 | 1 => json!({"send": {"from": from, "to": to, "amount": coins}}),
            2 => json!({"multi_send": {"from": from, "outputs": [
                {"to": to, "amount": coins},
                {"to": address(3), "amount": nibi},
            ]}}),
            3 => json!({"pay_fee": {"payer": from, "amount": nibi}}),
            4 => json!({"mint": {"minter": "mint", "amount": coins, "to": to}}),
            5 => json!({"burn": {
                "minter": "mint", "amount": coins, "from": from,
            }}),
            6 => json!({"change_wei": {"changes": [
                {"sub": {"address": from, "wei": wei}},
                {"add": {"address": to, "wei": wei}},
            ]}}),
            7 => json!({"change_wei": {"changes": [
                {"add": {"address": to, "wei": wei}},
            ]}}),
            _ => json!({"delegate": {
                "delegator": from, "pool": address(9), "amount": nibi,
            }}),
        };
        match bank.sudo(msg) {
            Ok(_) => passed += 1,
            Err(_) => failed += 1,
        }
    }
    assert!(passed > 1000 && failed > 100, "{passed} {failed}");
    bank
}

#[test]
fn both_designs_agree_and_conserve() {
    let bank = used_bank();
    let store = &bank.new.storage;
    let one = Uint256::from(WEI_PER_UNIBI);
    let mut wei = Uint256::zero();
    let mut nibi = Uint256::zero();
    for denom in DENOMS {
        let mut sum = Uint256::zero();
        for account in state::holders(store, denom, None, 100).unwrap() {
            let held = state::balance(store, &account, denom).unwrap();
            assert!(!held.is_zero());
            sum += held;
        }
        if denom == NIBI {
            // The EVM moves whole unibi too, so supply is checked below.
            nibi = sum;
        } else {
            assert_eq!(sum, state::supply(store, denom).unwrap());
        }
    }
    for (_, part) in state::wei_remainders(store, None, 100).unwrap() {
        assert!(!part.is_zero() && part < one);
        wei += part;
    }
    let net: String =
        serde_json::from_value(bank.query(json!({"net_wei": {}}))).unwrap();
    let net: Uint256 = net.parse().unwrap();
    let supply = state::supply(store, NIBI).unwrap();
    assert_eq!(nibi * one + wei, supply * one + net);

    // Queries with the same order in both designs answer the same bytes.
    for n in 0..10 {
        let address = address(n);
        bank.query(json!({"wei_balance": {"address": address}}));
        let all = bank.query(json!({"balances": {"address": address}}));
        for coin in all.as_array().unwrap() {
            bank.query(json!({"balances": {
                "address": address, "start_after": coin["denom"], "limit": 1,
            }}));
        }
    }
    // Holders and remainders have the same entries in another order.
    for denom in DENOMS {
        bank.same_entries("holders", json!({"denom": denom}));
    }
    bank.same_entries("wei_remainders", json!({}));
    for msg in ["policy", "total_supply", "all_metadata"] {
        bank.query(json!({ msg: {} }));
    }
    assert_eq!(bank.query(json!({"metadata": {"denom": NIBI}})), metadata());
    assert!(bank.query(json!({"metadata": {"denom": "none"}})).is_null());
    bank.query(json!({"minter": {"name": "mint"}}));
}

#[test]
fn layout() {
    let mut deps = mock_dependencies();
    let store = deps.as_mut().storage;
    let account = Account::parse(&address(1)).unwrap();
    let (zero, five) = (Uint256::zero(), Uint256::from(5u64));
    state::set_balance(store, &account, NIBI, zero, five);
    state::set_supply(store, NIBI, five);
    state::set_wei(store, &account, five);
    let raw = [37u8; 20];
    let expected: Records = vec![
        ([b"\0\x03wei".as_slice(), &raw].concat(), b"\"5\"".to_vec()),
        (
            [b"\0\x06holder\0\x05unibi".as_slice(), &raw].concat(),
            b"{}".to_vec(),
        ),
        (b"\0\x06supplyunibi".to_vec(), b"\"5\"".to_vec()),
        (
            [b"\0\x07balance\0\x14".as_slice(), &raw, b"unibi"].concat(),
            b"\"5\"".to_vec(),
        ),
    ];
    assert_eq!(records(&deps), expected);

    let store = deps.as_mut().storage;
    state::set_balance(store, &account, NIBI, five, zero);
    state::set_supply(store, NIBI, zero);
    state::set_wei(store, &account, zero);
    assert!(records(&deps).is_empty());
}

/// The Go converter escapes U+2028, unlike this contract's own writes.
#[test]
fn reads_metadata_written_by_go() {
    let mut deps = mock_dependencies();
    let go = metadata().to_string().replace('\u{2028}', "\\u2028");
    assert!(go.contains("\\u2028"));
    deps.storage.set(&state::METADATA.key(NIBI), go.as_bytes());
    let read = state::metadata(&deps.storage, NIBI).unwrap().unwrap();
    assert_eq!(json!(read), metadata());
}

/// The records of both contracts after the same operations. `convert_test.go`
/// turns the first list into the second, so activation gives the state this
/// contract would have built itself. Rewrite with `UPDATE_TESTDATA=1`.
#[test]
fn conversion_vectors() {
    let bank = used_bank();
    let list = |deps| -> Vec<[String; 2]> {
        let encode = |(key, value)| [hex::encode(key), hex::encode(value)];
        records(deps).into_iter().map(encode).collect()
    };
    let vectors = json!({"old": list(&bank.old), "new": list(&bank.new)});
    let text = serde_json::to_string_pretty(&vectors).unwrap() + "\n";
    let path = concat!(env!("CARGO_MANIFEST_DIR"), "/testdata/conversion.json");
    if std::env::var_os("UPDATE_TESTDATA").is_some() {
        std::fs::write(path, &text).unwrap();
    }
    assert!(
        std::fs::read_to_string(path).unwrap() == text,
        "stale {path}"
    );
}
