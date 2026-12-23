//! A client talks to a Rust node: a1's application, the block store, the
//! executor and the pool, behind this server. One validator signs the blocks.

use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::thread::JoinHandle;
use std::time::{Duration, SystemTime};

use base64::{prelude::BASE64_STANDARD, Engine};
use k256::ecdsa::{signature::Signer, Signature, SigningKey};
use nibiru_bft_crypto::PrivateKey;
use nibiru_bft_mempool::Config as PoolConfig;
use nibiru_bft_state::{handshake, Executor, Genesis, Store};
use nibiru_bft_types::*;
use nibiru_node::NodeApp;
use nibiru_node_fees::{bech32_address, MinGasPrice, U256};
use nibiru_node_tx::PubKey;
use nibiru_node_wasm_host::proto as wasm;
use nibiru_std::proto::cosmos::bank::v1beta1::{
    MsgSend, QueryBalanceRequest, QueryBalanceResponse,
};
use nibiru_std::proto::cosmos::base::abci::v1beta1::TxMsgData;
use nibiru_std::proto::cosmos::base::v1beta1::Coin;
use nibiru_std::proto::cosmos::tx::v1beta1::{
    mode_info, AuthInfo, Fee, ModeInfo, SignDoc, SignerInfo, TxBody, TxRaw,
};
use prost::Message;
use prost_types::Any;
use serde_json::{json, Value};
use tempfile::TempDir;

use crate::methods::tx_hash;
use crate::native::tests::{parts, NO_LIMITS};
use crate::server::tests::serve;
use crate::ws::tests::{call, Client};
use crate::{Config, NativeNode, Server};

const CHAIN: &str = "nibiru-localnet-0";

struct Wallet {
    key: SigningKey,
    number: u64,
    sequence: u64,
    gas_price: u64,
}

impl Wallet {
    fn new(seed: u8, number: u64) -> Self {
        Self {
            key: SigningKey::from_slice(&[seed; 32]).unwrap(),
            number,
            sequence: 0,
            gas_price: 1,
        }
    }

    fn public(&self) -> Vec<u8> {
        let point = self.key.verifying_key().to_encoded_point(true);
        point.as_bytes().to_vec()
    }

    fn address(&self) -> String {
        let key = PubKey::Secp256k1(self.public());
        bech32_address(&nibiru_node_ante::address(&key).unwrap())
    }

    /// Signs a transaction with the next sequence.
    fn sign(&mut self, gas: u64, type_url: &str, msg: impl Message) -> Bytes {
        self.sign_all(gas, vec![any(type_url, msg.encode_to_vec())])
    }

    fn sign_all(&mut self, gas: u64, messages: Vec<Any>) -> Bytes {
        #[derive(Clone, PartialEq, Message)]
        struct Key {
            #[prost(bytes = "vec", tag = "1")]
            key: Vec<u8>,
        }
        let body = TxBody {
            messages,
            ..Default::default()
        };
        let key = Key { key: self.public() }.encode_to_vec();
        let single = mode_info::Single { mode: 1 };
        let auth = AuthInfo {
            signer_infos: vec![SignerInfo {
                public_key: Some(any("/cosmos.crypto.secp256k1.PubKey", key)),
                mode_info: Some(ModeInfo {
                    sum: Some(mode_info::Sum::Single(single)),
                }),
                sequence: self.sequence,
            }],
            fee: Some(Fee {
                amount: vec![coin(gas * self.gas_price)],
                gas_limit: gas,
                ..Default::default()
            }),
            ..Default::default()
        };
        let doc = SignDoc {
            body_bytes: body.encode_to_vec().into(),
            auth_info_bytes: auth.encode_to_vec().into(),
            chain_id: CHAIN.into(),
            account_number: self.number,
        };
        let signature: Signature = self.key.sign(&doc.encode_to_vec());
        self.sequence += 1;
        TxRaw {
            body_bytes: doc.body_bytes,
            auth_info_bytes: doc.auth_info_bytes,
            signatures: vec![signature.to_bytes().to_vec().into()],
        }
        .encode_to_vec()
        .into()
    }
}

fn any(type_url: &str, value: Vec<u8>) -> Any {
    Any {
        type_url: type_url.into(),
        value,
    }
}

fn coin(amount: u64) -> Coin {
    Coin {
        denom: "unibi".into(),
        amount: amount.to_string(),
    }
}

fn genesis(validator: &PrivateKey, accounts: &[&Wallet]) -> Vec<u8> {
    let account = |w: &&Wallet| {
        json!({
            "@type": "/cosmos.auth.v1beta1.BaseAccount",
            "address": w.address(), "pub_key": null,
            "account_number": w.number.to_string(), "sequence": "0",
        })
    };
    let balance = |w: &&Wallet| {
        let coins = json!([{ "denom": "unibi", "amount": "1000000000" }]);
        json!({ "address": w.address(), "coins": coins })
    };
    let key = json!({
        "type": "tendermint/PubKeyEd25519",
        "value": BASE64_STANDARD.encode(validator.public().0),
    });
    let everybody = json!({ "permission": "Everybody", "addresses": [] });
    let genesis = json!({
        "genesis_time": "2024-01-01T00:00:00Z",
        "chain_id": CHAIN,
        "validators": [{ "pub_key": key, "power": "10", "name": "" }],
        "app_state": {
            "auth": {
                "params": {
                    "max_memo_characters": "256", "tx_sig_limit": "7",
                    "tx_size_cost_per_byte": "10",
                    "sig_verify_cost_ed25519": "590",
                    "sig_verify_cost_secp256k1": "1000",
                },
                "accounts": accounts.iter().map(account).collect::<Vec<_>>(),
            },
            "bank": {
                "params": { "send_enabled": [], "default_send_enabled": true },
                "balances": accounts.iter().map(balance).collect::<Vec<_>>(),
                "supply": [], "denom_metadata": [], "send_enabled": [],
                "wei_balances": [],
            },
            "staking": { "params": {
                "unbonding_time": "1814400s", "max_validators": 100,
                "max_entries": 7, "historical_entries": 3,
                "bond_denom": "unibi",
                "min_commission_rate": "0.050000000000000000",
            } },
            "sudo": {
                "sudoers": { "root": accounts[0].address(), "roles": [] },
            },
            "wasm": { "params": {
                "code_upload_access": everybody,
                "instantiate_default_permission": "Everybody",
            } },
        },
    });
    genesis.to_string().into_bytes()
}

/// Proposes, checks, signs, stores and runs blocks until `stop` is set, as a
/// validator that is alone does.
fn make_blocks(
    executor: &Executor,
    store: &Store,
    mut state: State,
    key: &PrivateKey,
    stop: &AtomicBool,
) {
    let mut last: Option<ExtendedCommit> = None;
    while !stop.load(Ordering::Relaxed) {
        let validator = state.validators.validators()[0].address.clone();
        let block = executor
            .create_proposal(&state, last.as_ref(), validator.clone())
            .unwrap();
        executor.validate(&state, &block, true).unwrap();
        assert!(executor.process_proposal(&state, &block).unwrap());
        let parts = block.part_set();
        let id = BlockId {
            hash: block.hash(),
            parts: parts.header().clone(),
        };
        let now = SystemTime::UNIX_EPOCH.elapsed().unwrap().as_nanos();
        let mut vote = Vote {
            vote_type: VoteType::Precommit,
            height: block.header.height,
            round: 0,
            block_id: id.clone(),
            timestamp: Time::from_unix_nanos(now as i64),
            validator_address: validator,
            validator_index: 0,
            signature: Bytes::new(),
            extension: Bytes::new(),
            extension_signature: Bytes::new(),
        };
        let signature = key.sign(&vote.sign_bytes(CHAIN));
        vote.signature = Bytes::copy_from_slice(&signature);
        let commit = Commit {
            height: vote.height,
            round: 0,
            block_id: id.clone(),
            signatures: vec![vote.commit_sig()],
        };
        let seen = ExtendedCommit::from(commit);
        store.save_block(&block, &parts, &seen, false).unwrap();
        state = executor.apply(&state, id, Arc::new(block)).unwrap();
        last = Some(seen);
        std::thread::sleep(Duration::from_millis(50));
    }
}

/// Sends requests on one WebSocket and listens for transactions on another.
struct User {
    requests: Client,
    txs: Client,
}

impl User {
    fn connect(address: &str) -> Self {
        let mut txs = Client::connect(address);
        let query = json!({ "query": "tm.event='Tx'" });
        let answer = txs.ask(&call(json!(1), "subscribe", query));
        assert!(answer.contains(r#""result":{}"#), "{answer}");
        Self {
            requests: Client::connect(address),
            txs,
        }
    }

    fn try_ask(&mut self, method: &str, params: Value) -> Value {
        let answer = self.requests.ask(&call(json!(1), method, params));
        serde_json::from_str(&answer).unwrap()
    }

    fn ask(&mut self, method: &str, params: Value) -> Value {
        let mut answer = self.try_ask(method, params);
        assert_eq!(answer["error"], Value::Null, "{method}: {answer}");
        answer["result"].take()
    }

    /// Sends a transaction, waits until the subscription shows it, and returns
    /// its result from `block_results`.
    fn run(&mut self, tx: &Bytes) -> Value {
        let params = json!({ "tx": BASE64_STANDARD.encode(tx) });
        let sent = self.ask("broadcast_tx_sync", params);
        assert_eq!(sent["code"], 0, "{sent}");
        let hash = hex::encode_upper(tx_hash(tx));
        assert_eq!(sent["hash"], hash);

        // Nobody else sends any, so it is the next one.
        let event: Value = serde_json::from_str(&self.txs.receive()).unwrap();
        let event = &event["result"];
        assert_eq!(event["events"]["tx.hash"], json!([hash]), "{event}");
        let found = &event["data"]["value"]["TxResult"];
        assert_eq!(found["tx"], BASE64_STANDARD.encode(tx));
        let at = json!({ "height": found["height"] });

        let block = self.ask("block", at.clone());
        assert_eq!(block["block"]["data"]["txs"], json!([found["tx"]]));
        let mut results = self.ask("block_results", at);
        let result = results["txs_results"][0].take();
        assert_eq!(result["code"], 0, "{result}");
        assert_eq!(result["data"], found["result"]["data"]);
        result
    }

    fn query<R: Message + Default>(
        &mut self,
        path: &str,
        request: impl Message,
    ) -> R {
        let data = hex::encode(request.encode_to_vec());
        let params = json!({ "path": path, "data": data });
        let answer = self.ask("abci_query", params);
        let answer = &answer["response"];
        assert_eq!(answer["code"], 0, "{path}: {answer}");
        let value = answer["value"].as_str().unwrap();
        R::decode(&BASE64_STANDARD.decode(value).unwrap()[..]).unwrap()
    }

    fn balance(&mut self, address: &str) -> String {
        let request = QueryBalanceRequest {
            address: address.into(),
            denom: "unibi".into(),
        };
        let path = "/cosmos.bank.v1beta1.Query/Balance";
        let found: QueryBalanceResponse = self.query(path, request);
        found.balance.unwrap().amount
    }
}

/// The first response of a transaction.
fn response<R: Message + Default>(result: &Value) -> R {
    let data = BASE64_STANDARD.decode(result["data"].as_str().unwrap());
    let data = TxMsgData::decode(&data.unwrap()[..]).unwrap();
    R::decode(&data.msg_responses[0].value[..]).unwrap()
}

/// A node that makes blocks, and a client of it.
struct Running {
    user: User,
    /// What the application failed on.
    failed: Arc<Mutex<Vec<String>>>,
    stop: Arc<AtomicBool>,
    blocks: JoinHandle<()>,
    _dir: TempDir,
}

impl Running {
    fn start(accounts: &[&Wallet]) -> Self {
        let dir = tempfile::tempdir().unwrap();
        let key = PrivateKey::from_seed([3; 32]);
        let file = genesis(&key, accounts);
        let store = Store::open(&dir.path().join("bft.redb")).unwrap();
        let store = Arc::new(store);
        // 0.025 unibi, per gas.
        let price = MinGasPrice {
            denom: "unibi".into(),
            price_e18: U256::from(25_000_000_000_000_000u64),
        };
        let app = Arc::new(NodeApp::open(dir.path(), vec![price]).unwrap());
        let genesis = Genesis::from_json(&file).unwrap();
        let state = handshake(&*app, &store, &genesis).unwrap();
        let config = PoolConfig::default();
        let mut parts = parts(store.clone(), app, config, NO_LIMITS);
        let failed = Arc::new(Mutex::new(Vec::new()));
        let log = failed.clone();
        parts.app_failed =
            Box::new(move |e| log.lock().unwrap().push(e.to_string()));
        let executor = parts.executor.clone();
        let node = Arc::new(NativeNode::new(parts, &file).unwrap());
        let address = serve(Server::new(node, None, Config::default()));
        let user = User::connect(&address);
        let stop = Arc::new(AtomicBool::new(false));
        let stopped = stop.clone();
        let blocks = std::thread::spawn(move || {
            make_blocks(&executor, &store, state, &key, &stopped)
        });
        Self {
            user,
            failed,
            stop,
            blocks,
            _dir: dir,
        }
    }

    fn stop(self) {
        self.stop.store(true, Ordering::Relaxed);
        self.blocks.join().unwrap();
        assert_eq!(*self.failed.lock().unwrap(), Vec::<String>::new());
    }
}

fn transfer(from: &mut Wallet, to: &Wallet, amount: u64) -> Bytes {
    let msg = MsgSend {
        from_address: from.address(),
        to_address: to.address(),
        amount: vec![coin(amount)],
    };
    from.sign(200_000, "/cosmos.bank.v1beta1.MsgSend", msg)
}

#[test]
fn a_client_uses_a_node_without_go() {
    let (mut a, b) = (Wallet::new(1, 0), Wallet::new(2, 1));
    let mut node = Running::start(&[&a, &b]);
    let user = &mut node.user;

    let paid = transfer(&mut a, &b, 5);
    let result = user.run(&paid);
    let events = result["events"].as_array().unwrap();
    assert!(events.iter().any(|e| e["type"] == "transfer"), "{result}");
    assert_eq!(user.balance(&b.address()), "1000000005");

    // The pool knows it.
    let encoded = json!({ "tx": BASE64_STANDARD.encode(&paid) });
    let again = user.try_ask("broadcast_tx_sync", encoded);
    assert_eq!(again["error"]["data"], "tx already exists in cache");

    // A contract that pays what it holds to `b` when `a` tells it to.
    let code = concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../../x/wasm/testdata/hackatom.wasm"
    );
    let msg = wasm::MsgStoreCode {
        sender: a.address().into(),
        wasm_byte_code: std::fs::read(code).unwrap(),
        ..Default::default()
    };
    let tx = a.sign(20_000_000, "/cosmwasm.wasm.v1.MsgStoreCode", msg);
    let stored: wasm::MsgStoreCodeResponse = response(&user.run(&tx));
    let init = json!({ "verifier": a.address(), "beneficiary": b.address() });
    let msg = wasm::MsgInstantiateContract {
        sender: a.address().into(),
        code_id: stored.code_id,
        label: "escrow".into(),
        msg: init.to_string().into_bytes(),
        funds: vec![coin(100)],
        ..Default::default()
    };
    let path = "/cosmwasm.wasm.v1.MsgInstantiateContract";
    let tx = a.sign(2_000_000, path, msg);
    let created: wasm::MsgInstantiateContractResponse = response(&user.run(&tx));
    assert_eq!(user.balance(&created.address), "100");
    let msg = wasm::MsgExecuteContract {
        sender: a.address().into(),
        contract: created.address.clone().into(),
        msg: br#"{"release":{}}"#.to_vec(),
        ..Default::default()
    };
    let tx = a.sign(1_000_000, "/cosmwasm.wasm.v1.MsgExecuteContract", msg);
    let result = user.run(&tx);
    let events = result["events"].as_array().unwrap();
    assert!(events.iter().any(|e| e["type"] == "wasm"), "{result}");
    assert_eq!(user.balance(&created.address), "0");
    assert_eq!(user.balance(&b.address()), "1000000105");

    let status = user.ask("status", json!({}));
    assert_eq!(status["node_info"]["network"], CHAIN);
    let waiting = user.ask("num_unconfirmed_txs", json!({}));
    assert_eq!(waiting["total"], "0");

    node.stop();
}

#[test]
fn refuses_an_invalid_transaction_and_takes_the_next_good_one() {
    let (mut a, b) = (Wallet::new(1, 0), Wallet::new(2, 1));
    let mut node = Running::start(&[&a, &b]);
    node.user.run(&transfer(&mut a, &b, 5));

    let next = || Wallet {
        sequence: 1,
        ..Wallet::new(1, 0)
    };
    let mut signed = TxRaw::decode(transfer(&mut next(), &b, 6)).unwrap();
    signed.signatures = vec![vec![1; 64].into()];
    let bad_signature = Bytes::from(signed.encode_to_vec());
    let old_sequence = transfer(&mut Wallet::new(1, 0), &b, 6);
    let mut cheap = next();
    cheap.gas_price = 0;
    let no_fee = transfer(&mut cheap, &b, 6);
    let undecodable = Bytes::from_static(b"not a transaction");

    // The codes of the Cosmos SDK, which clients look for.
    for (name, tx, code) in [
        ("bad signature", bad_signature, 4),
        ("old sequence", old_sequence, 32),
        ("no fee", no_fee, 13),
        ("undecodable", undecodable, 2),
    ] {
        let params = json!({ "tx": BASE64_STANDARD.encode(&tx) });
        let sent = node.user.ask("broadcast_tx_sync", params);
        assert_eq!(sent["codespace"], "sdk", "{name}: {sent}");
        assert_eq!(sent["code"], code, "{name}: {sent}");
    }

    node.user.run(&transfer(&mut a, &b, 7));
    assert_eq!(node.user.balance(&b.address()), "1000000012");
    node.stop();
}
