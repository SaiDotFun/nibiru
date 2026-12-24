use std::path::Path;
use std::sync::Arc;
use std::time::{Duration, Instant};

use bytes::Bytes;
use k256::ecdsa::{signature::Signer, Signature, SigningKey};
use nibiru_bft_proto::types::{
    BlockParams, ConsensusParams, EvidenceParams, ValidatorParams,
};
use nibiru_node_abci::{abci::*, Application};
use nibiru_node_fees::bech32_address;
use nibiru_node_store::{store_key, FlatStore};
use nibiru_node_tx::PubKey;
use nibiru_node_types::{KvRead, KvWrite, MemStore, StateStore};
use nibiru_node_wasm_host::{keys, proto as wasm};
use nibiru_std::proto::cosmos::auth::v1beta1::{
    QueryAccountRequest, QueryAccountResponse,
};
use nibiru_std::proto::cosmos::bank::v1beta1::{
    MsgSend, QueryBalanceRequest, QueryBalanceResponse,
};
use nibiru_std::proto::cosmos::base::abci::v1beta1::TxMsgData;
use nibiru_std::proto::cosmos::base::v1beta1::Coin;
use nibiru_std::proto::cosmos::tx::v1beta1::{
    mode_info, AuthInfo, Fee, ModeInfo, SignDoc, SignerInfo, SimulateRequest,
    SimulateResponse, TxBody, TxRaw,
};
use prost::Message;
use prost_types::Any;
use serde_json::json;

use crate::steps::check_modules;
use crate::{header, Config, LocalChain, NodeApp, STORES};

const CHAIN: &str = "nibiru-localnet-0";
const START: i64 = 1_700_000_000_000_000_000;
const SECOND: i64 = 1_000_000_000;

struct Wallet {
    key: SigningKey,
    number: u64,
    sequence: u64,
}

impl Wallet {
    fn new(seed: u8, number: u64) -> Self {
        Self {
            key: SigningKey::from_slice(&[seed; 32]).unwrap(),
            number,
            sequence: 0,
        }
    }

    fn public(&self) -> Vec<u8> {
        self.key
            .verifying_key()
            .to_encoded_point(true)
            .as_bytes()
            .to_vec()
    }

    fn address(&self) -> String {
        bech32_address(
            &nibiru_node_ante::address(&PubKey::Secp256k1(self.public()))
                .unwrap(),
        )
    }

    /// Signs a transaction with the next sequence.
    fn sign(&mut self, gas: u64, type_url: &str, msg: impl Message) -> Bytes {
        let body = TxBody {
            messages: vec![Any {
                type_url: type_url.into(),
                value: msg.encode_to_vec(),
            }],
            ..Default::default()
        };
        #[derive(Clone, PartialEq, Message)]
        struct Key {
            #[prost(bytes = "vec", tag = "1")]
            key: Vec<u8>,
        }
        let public = Any {
            type_url: "/cosmos.crypto.secp256k1.PubKey".into(),
            value: Key { key: self.public() }.encode_to_vec(),
        };
        let single = mode_info::Single { mode: 1 };
        let auth = AuthInfo {
            signer_infos: vec![SignerInfo {
                public_key: Some(public),
                mode_info: Some(ModeInfo {
                    sum: Some(mode_info::Sum::Single(single)),
                }),
                sequence: self.sequence,
            }],
            fee: Some(Fee {
                amount: vec![coin(gas)],
                gas_limit: gas,
                ..Default::default()
            }),
            ..Default::default()
        };
        let (body_bytes, auth_info_bytes) =
            (body.encode_to_vec(), auth.encode_to_vec());
        let doc = SignDoc {
            body_bytes: body_bytes.clone().into(),
            auth_info_bytes: auth_info_bytes.clone().into(),
            chain_id: CHAIN.into(),
            account_number: self.number,
        };
        let signature: Signature = self.key.sign(&doc.encode_to_vec());
        self.sequence += 1;
        TxRaw {
            body_bytes: body_bytes.into(),
            auth_info_bytes: auth_info_bytes.into(),
            signatures: vec![signature.to_bytes().to_vec().into()],
        }
        .encode_to_vec()
        .into()
    }
}

fn coin(amount: u64) -> Coin {
    Coin {
        denom: "unibi".into(),
        amount: amount.to_string(),
    }
}

fn genesis(accounts: &[&Wallet]) -> Vec<u8> {
    let account = |w: &&Wallet| {
        json!({
            "@type": "/cosmos.auth.v1beta1.BaseAccount", "address": w.address(),
            "pub_key": null, "account_number": w.number.to_string(), "sequence": "0",
        })
    };
    let balance = |w: &&Wallet| json!({ "address": w.address(), "coins": [{ "denom": "unibi", "amount": "1000000000" }] });
    json!({
        "auth": {
            "params": {
                "max_memo_characters": "256", "tx_sig_limit": "7", "tx_size_cost_per_byte": "10",
                "sig_verify_cost_ed25519": "590", "sig_verify_cost_secp256k1": "1000",
            },
            "accounts": accounts.iter().map(account).collect::<Vec<_>>(),
        },
        "bank": {
            "params": { "send_enabled": [], "default_send_enabled": true },
            "balances": accounts.iter().map(balance).collect::<Vec<_>>(),
            "supply": [], "denom_metadata": [], "send_enabled": [], "wei_balances": [],
        },
        "staking": { "params": {
            "unbonding_time": "1814400s", "max_validators": 100, "max_entries": 7,
            "historical_entries": 3, "bond_denom": "unibi",
            "min_commission_rate": "0.050000000000000000",
        } },
        "sudo": { "sudoers": { "root": accounts[0].address(), "roles": [] } },
        "wasm": { "params": {
            "code_upload_access": { "permission": "Everybody", "addresses": [] },
            "instantiate_default_permission": "Everybody",
        } },
    })
    .to_string()
    .into_bytes()
}

fn open(dir: &Path, accounts: &[&Wallet]) -> (Arc<NodeApp>, LocalChain) {
    let app = Arc::new(NodeApp::open(dir, vec![]).unwrap());
    let params = ConsensusParams {
        block: Some(BlockParams {
            max_bytes: 5_000_000,
            max_gas: 100_000_000,
        }),
        evidence: Some(EvidenceParams {
            max_age_num_blocks: 302_400,
            max_age_duration: Some(nibiru_bft_proto::Duration {
                seconds: 1_814_400,
                nanos: 0,
            }),
            max_bytes: 10_000,
        }),
        validator: Some(ValidatorParams {
            pub_key_types: vec!["ed25519".into()],
        }),
        ..Default::default()
    };
    let chain =
        LocalChain::start(app.clone(), CHAIN, START, params, genesis(accounts))
            .unwrap();
    (app, chain)
}

/// A chain that already has blocks.
fn go_on(app: &Arc<NodeApp>) -> LocalChain {
    let params = ConsensusParams::default();
    LocalChain::start(app.clone(), CHAIN, START, params, vec![]).unwrap()
}

fn query<R: Message + Default>(
    app: &NodeApp,
    height: i64,
    path: &str,
    data: impl Message,
) -> R {
    let r = app
        .query(RequestQuery {
            path: path.into(),
            data: data.encode_to_vec().into(),
            height,
            ..Default::default()
        })
        .unwrap();
    assert_eq!(r.code, 0, "{path}: {}", r.log);
    R::decode(r.value).unwrap()
}

fn balance(app: &NodeApp, height: i64, address: &str) -> String {
    let request = QueryBalanceRequest {
        address: address.into(),
        denom: "unibi".into(),
    };
    let path = "/cosmos.bank.v1beta1.Query/Balance";
    query::<QueryBalanceResponse>(app, height, path, request)
        .balance
        .unwrap()
        .amount
}

fn send(from: &mut Wallet, to: &str, amount: u64) -> Bytes {
    let msg = MsgSend {
        from_address: from.address(),
        to_address: to.into(),
        amount: vec![coin(amount)],
    };
    from.sign(200_000, "/cosmos.bank.v1beta1.MsgSend", msg)
}

/// The first response of a transaction that must have succeeded.
fn response<R: Message + Default>(result: &ExecTxResult) -> R {
    assert_eq!(result.code, 0, "{}", result.log);
    let data = TxMsgData::decode(result.data.clone()).unwrap();
    R::decode(&data.msg_responses[0].value[..]).unwrap()
}

#[test]
fn transfers_run_in_blocks_and_survive_a_restart() {
    let dir = tempfile::tempdir().unwrap();
    let (mut a, b) = (Wallet::new(1, 0), Wallet::new(2, 1));
    let to = b.address();
    let (app, mut chain) = open(dir.path(), &[&a, &b]);
    assert!(app
        .info(RequestInfo::default())
        .unwrap()
        .last_block_app_hash
        .is_empty());

    chain.produce(START + SECOND, vec![]).unwrap();
    let paid = send(&mut a, &to, 5);
    let check = |tx: &Bytes| {
        let request = RequestCheckTx {
            tx: tx.clone(),
            ..Default::default()
        };
        app.check_tx(request).unwrap()
    };
    assert_eq!(check(&paid).code, 0);
    assert_eq!(
        check(&paid).code,
        32,
        "the mempool state has the next sequence"
    );

    let too_much = send(&mut a, &to, 2_000_000_000);
    let garbage = Bytes::from_static(b"\xff\xff");
    let txs = vec![paid.clone(), too_much, garbage, paid];
    let block = chain.produce(START + 2 * SECOND, txs).unwrap();
    let codes: Vec<_> = block
        .tx_results
        .iter()
        .map(|r| (&r.codespace[..], r.code))
        .collect();
    assert_eq!(codes, [("", 0), ("sdk", 5), ("sdk", 2), ("sdk", 32)]);
    assert!(block.tx_results[1]
        .log
        .starts_with("failed to execute message; message index: 0"));
    assert_eq!(block.tx_results[2].gas_used, 0);
    let first = &block.tx_results[0];
    let kinds: Vec<_> = first.events.iter().map(|e| e.r#type.as_str()).collect();
    assert!(
        kinds.contains(&"message") && kinds.contains(&"transfer"),
        "{kinds:?}"
    );

    // Both transactions that passed the checks paid their fee.
    assert_eq!(balance(&app, 0, &to), "1000000005");
    assert_eq!(
        balance(&app, 1, &to),
        "1000000000",
        "the state after block 1"
    );
    assert_eq!(
        balance(&app, 0, &a.address()),
        (1_000_000_000 - 5 - 400_000).to_string()
    );

    let info = app.info(RequestInfo::default()).unwrap();
    assert_eq!(info.last_block_height, 2);
    assert_eq!(info.last_block_app_hash, block.app_hash);
    drop((app, chain));

    let (app, mut chain) = open(dir.path(), &[&a, &b]);
    assert_eq!(app.info(RequestInfo::default()).unwrap(), info);
    let state = app.state_at(None).unwrap();
    assert_eq!(
        (state.ctx.height, state.ctx.time_unix_nanos),
        (2, START + 2 * SECOND)
    );
    let more = send(&mut a, &to, 7);
    let block = chain.produce(START + 3 * SECOND, vec![more]).unwrap();
    assert_eq!(block.tx_results[0].code, 0, "{}", block.tx_results[0].log);
    assert_eq!(balance(&app, 0, &to), "1000000012");
}

#[test]
fn headers_are_kept_for_the_configured_number_of_blocks() {
    let dir = tempfile::tempdir().unwrap();
    let (app, mut chain) = open(dir.path(), &[&Wallet::new(1, 0)]);
    for i in 1..=5 {
        chain.produce(START + i * SECOND, vec![]).unwrap();
    }
    let state = app.state_at(None).unwrap();
    let kept: Vec<_> = (0..=6)
        .filter(|h| header(&*state.view, *h).unwrap().is_some())
        .collect();
    assert_eq!(kept, [3, 4, 5]);
    // Go's key for height 5: 0x50 and the decimal height.
    let key = store_key("staking", b"\x505");
    let bytes = state.view.get(&key).unwrap().unwrap();
    // A header (field 1) that starts with its version (field 1), block 11.
    assert_eq!((bytes[0], &bytes[3..7]), (0x0a, &[0x0a, 2, 8, 11][..]));
}

#[test]
fn clients_simulate_through_abci_query() {
    let dir = tempfile::tempdir().unwrap();
    let mut a = Wallet::new(1, 0);
    let to = Wallet::new(2, 1).address();
    let (app, mut chain) = open(dir.path(), &[&a]);
    chain.produce(START + SECOND, vec![]).unwrap();

    // CosmJS sends no valid signature here.
    let mut tx = TxRaw::decode(send(&mut a, &to, 5)).unwrap();
    tx.signatures = vec![Bytes::new()];
    let request = SimulateRequest {
        tx_bytes: tx.encode_to_vec().into(),
        ..Default::default()
    };
    let path = "/cosmos.tx.v1beta1.Service/Simulate";
    let r: SimulateResponse = query(&app, 0, path, request);
    assert!(r.gas_info.unwrap().gas_used > 50_000);
    assert_eq!(r.result.unwrap().msg_responses.len(), 1);
    assert_eq!(balance(&app, 0, &to), "0", "nothing is kept");

    let account = QueryAccountRequest {
        address: a.address(),
    };
    let account: QueryAccountResponse =
        query(&app, 0, "/cosmos.auth.v1beta1.Query/Account", account);
    assert!(account.account.is_some());

    let failing = |path: &str, height| {
        let request = RequestQuery {
            path: path.into(),
            height,
            ..Default::default()
        };
        app.query(request).unwrap().code
    };
    assert_eq!(failing("/no.such.Query/Method", 0), 6);
    for path in [
        "/no.such.Query/Method",
        "/cosmos.bank.v1beta1.Query/NoSuchMethod",
        "/cosmos.staking.v1beta1.Query/NoSuchMethod",
        "/cosmwasm.wasm.v1.Query/NoSuchMethod",
    ] {
        let request = RequestQuery {
            path: path.into(),
            data: Bytes::from_static(b"\x0a\x02ab"),
            ..Default::default()
        };
        let log = app.query(request).unwrap().log;
        assert_eq!(log, "unknown query path: unknown request", "{path}");
    }
    assert_eq!(failing(path, 99), 26);
    assert_eq!(failing(path, -1), 18);
}

#[test]
fn a_proposal_holds_what_its_block_can_run() {
    let dir = tempfile::tempdir().unwrap();
    let (mut a, mut b) = (Wallet::new(1, 0), Wallet::new(2, 1));
    let (app, mut chain) = open(dir.path(), &[&a, &b]);
    chain.produce(START + SECOND, vec![]).unwrap();
    let (first, second) =
        (send(&mut a, &b.address(), 1), send(&mut a, &b.address(), 2));
    let other = send(&mut b, &a.address(), 3);
    let garbage = Bytes::from_static(b"\xff");

    let prepare = |txs: &[&Bytes], max_tx_bytes| {
        let request = RequestPrepareProposal {
            txs: txs.iter().map(|tx| (*tx).clone()).collect(),
            max_tx_bytes,
            height: 2,
            time: Some(
                nibiru_bft_types::Time::from_unix_nanos(START + 2 * SECOND)
                    .into(),
            ),
            ..Default::default()
        };
        app.prepare_proposal(request).unwrap().txs
    };
    // A sequence that comes too early is left out, like bytes that do not decode.
    let good = prepare(&[&second, &garbage, &first, &other], 10_000);
    assert_eq!(good, [first.clone(), other.clone()]);
    assert_eq!(
        prepare(&[&first, &second, &other], 10_000),
        [first.clone(), second.clone(), other]
    );
    assert_eq!(
        prepare(&[&first, &second], first.len() as i64 + 10),
        std::slice::from_ref(&first)
    );

    let process = |txs| {
        let request = RequestProcessProposal {
            txs,
            height: 2,
            time: Some(
                nibiru_bft_types::Time::from_unix_nanos(START + 2 * SECOND)
                    .into(),
            ),
            ..Default::default()
        };
        app.process_proposal(request).unwrap().status
    };
    use response_process_proposal::ProposalStatus;
    assert_eq!(process(good), ProposalStatus::Accept as i32);
    assert_eq!(process(vec![second, first]), ProposalStatus::Reject as i32);

    // Another node chose these values. They must not stop this one.
    let year_9999 = nibiru_bft_types::Time::new(253_370_764_800, 0).unwrap();
    for (height, time) in [
        (2, Some(year_9999.into())),
        (2, None),
        (-1, Some(year_9999.into())),
    ] {
        let request = RequestProcessProposal {
            height,
            time,
            ..Default::default()
        };
        let status = app.process_proposal(request).unwrap().status;
        assert_eq!(status, ProposalStatus::Reject as i32);
    }
}

/// Consensus replaces its params with what this answer holds.
#[test]
fn init_chain_leaves_the_params_of_the_genesis_file() {
    let dir = tempfile::tempdir().unwrap();
    let app = NodeApp::open(dir.path(), vec![]).unwrap();
    let response = app
        .init_chain(RequestInitChain {
            chain_id: CHAIN.into(),
            time: Some(nibiru_bft_types::Time::from_unix_nanos(START).into()),
            consensus_params: Some(ConsensusParams::default()),
            app_state_bytes: genesis(&[&Wallet::new(1, 0)]).into(),
            initial_height: 1,
            ..Default::default()
        })
        .unwrap();
    assert_eq!(response.consensus_params, None);
    assert!(response.validators.is_empty());
}

/// The milestone: a contract is stored, created, called and queried.
#[test]
fn a_contract_runs_and_survives_a_restart() {
    let dir = tempfile::tempdir().unwrap();
    let (mut a, b) = (Wallet::new(1, 0), Wallet::new(2, 1));
    let (app, mut chain) = open(dir.path(), &[&a, &b]);
    chain.produce(START + SECOND, vec![]).unwrap();

    let repo = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../..");
    let code =
        std::fs::read(repo.join("x/wasm/testdata/hackatom.wasm")).unwrap();
    let store = wasm::MsgStoreCode {
        sender: a.address().into(),
        wasm_byte_code: code,
        ..Default::default()
    };
    let store = a.sign(20_000_000, "/cosmwasm.wasm.v1.MsgStoreCode", store);
    let init = json!({ "verifier": a.address(), "beneficiary": b.address() });
    let create = wasm::MsgInstantiateContract {
        sender: a.address().into(),
        code_id: 3,
        label: "escrow".into(),
        msg: init.to_string().into_bytes(),
        funds: vec![nibiru_std::proto::cosmos::base::v1beta1::Coin {
            denom: "unibi".into(),
            amount: "100".into(),
        }],
        ..Default::default()
    };
    let create = a.sign(
        2_000_000,
        "/cosmwasm.wasm.v1.MsgInstantiateContract",
        create,
    );
    let block = chain
        .produce(START + 2 * SECOND, vec![store, create])
        .unwrap();
    let stored: wasm::MsgStoreCodeResponse = response(&block.tx_results[0]);
    // The chain's own contracts have the first two, as on a Go node.
    assert_eq!(stored.code_id, 3);
    let created: wasm::MsgInstantiateContractResponse =
        response(&block.tx_results[1]);
    let contract = created.address;
    assert_eq!(balance(&app, 0, &contract), "100");
    drop((app, chain));

    let (app, mut chain) = open(dir.path(), &[&a, &b]);
    let smart = |app: &NodeApp, msg: &str| {
        #[derive(Clone, PartialEq, Message)]
        struct Smart {
            #[prost(string, tag = "1")]
            address: String,
            #[prost(string, tag = "2")]
            query: String,
        }
        #[derive(Clone, PartialEq, Message)]
        struct Answer {
            #[prost(string, tag = "1")]
            data: String,
        }
        let request = Smart {
            address: contract.clone(),
            query: msg.into(),
        };
        query::<Answer>(
            app,
            0,
            "/cosmwasm.wasm.v1.Query/SmartContractState",
            request,
        )
        .data
    };
    let verifier = json!({ "verifier": a.address() }).to_string();
    assert_eq!(smart(&app, r#"{"verifier":{}}"#), verifier);

    // The contract pays its balance to the beneficiary.
    let release = wasm::MsgExecuteContract {
        sender: a.address().into(),
        contract: contract.clone().into(),
        msg: br#"{"release":{}}"#.to_vec(),
        ..Default::default()
    };
    let release =
        a.sign(1_000_000, "/cosmwasm.wasm.v1.MsgExecuteContract", release);
    let block = chain.produce(START + 3 * SECOND, vec![release]).unwrap();
    assert_eq!(block.tx_results[0].code, 0, "{}", block.tx_results[0].log);
    assert_eq!(balance(&app, 0, &contract), "0");
    assert_eq!(balance(&app, 0, &b.address()), "1000000100");
}

/// Go's own x/epochs would go on where this node does nothing.
#[test]
fn a_state_whose_modules_need_go_is_refused() {
    let start = |records: &[(&str, &[u8])], role: Option<&str>| {
        let mut state = MemStore::default();
        for (name, key) in records {
            state.set(&store_key(name, key), b"x").unwrap();
        }
        if let Some(role) = role {
            state.set(&keys::x_contract(role), &[7; 32]).unwrap();
        }
        check_modules(&state).map_err(|e| e.to_string())
    };
    for (name, role) in [
        ("epochs", "x/epochs"),
        ("inflation", "x/mint"),
        ("slashing", "x/slashing"),
        ("distribution", "x/distribution"),
        ("gov", "x/gov"),
    ] {
        let error = start(&[(name, b"1")], None).unwrap_err();
        assert!(error.contains(role), "{error}");
        start(&[(name, b"1")], Some(role)).unwrap();
    }
    // A validator, and then what a chain without x-staking has.
    let validator: &[_] = &[("staking", &b"\x21v"[..])];
    assert!(start(validator, None).is_err());
    start(validator, Some("x/staking")).unwrap();
    start(&[("staking", b"\x505"), ("staking", b"\x51")], None).unwrap();
    // Stores that sort next to them, and a chain without a hooks contract.
    start(&[("evidence", b"1"), ("sudo", b"1")], None).unwrap();

    let dir = tempfile::tempdir().unwrap();
    let store = FlatStore::open(dir.path().join("state"), &STORES).unwrap();
    let epoch = (store_key("epochs", b"1"), Some(b"x".to_vec()));
    store.commit(1, [epoch].into()).unwrap();
    let config = Config {
        wasm_dir: dir.path().join("wasm"),
        min_gas_prices: vec![],
    };
    let error = NodeApp::from_store(store, config, &[]).err().unwrap();
    assert!(error.to_string().contains("x/epochs"), "{error}");
}

#[test]
fn a_node_restored_from_a_snapshot_runs_the_next_block() {
    let (dir, other) = (tempfile::tempdir().unwrap(), tempfile::tempdir());
    let other = other.unwrap();
    let (mut a, b) = (Wallet::new(1, 0), Wallet::new(2, 1));
    let start = |dir: &Path| {
        let app = NodeApp::open(dir, vec![]).unwrap();
        app.with_snapshots(&dir.join("snapshots"), 2, 1).unwrap()
    };
    // The first block commits the genesis.
    drop(
        open(dir.path(), &[&a, &b])
            .1
            .produce(START + SECOND, vec![]),
    );
    let app = Arc::new(start(dir.path()));
    let mut chain = go_on(&app);
    let to = b.address();
    let paid = send(&mut a, &to, 5);
    chain.produce(START + 2 * SECOND, vec![paid]).unwrap();

    let list = || app.list_snapshots(RequestListSnapshots {}).unwrap();
    let until = Instant::now() + Duration::from_secs(60);
    while list().snapshots.is_empty() && Instant::now() < until {
        std::thread::sleep(Duration::from_millis(20));
    }
    let snapshot = list().snapshots.remove(0);
    assert_eq!((snapshot.height, snapshot.format), (2, 4));
    let chunk = |chunk| {
        let request = RequestLoadSnapshotChunk {
            height: snapshot.height,
            format: snapshot.format,
            chunk,
        };
        app.load_snapshot_chunk(request).unwrap().chunk
    };

    let restored = Arc::new(start(other.path()));
    let offer = |app_hash: &[u8]| {
        let request = RequestOfferSnapshot {
            snapshot: Some(snapshot.clone()),
            app_hash: app_hash.to_vec().into(),
        };
        restored.offer_snapshot(request).unwrap().result
    };
    let apply = |index, chunk| {
        let request = RequestApplySnapshotChunk {
            index,
            chunk,
            sender: "peer".into(),
        };
        restored.apply_snapshot_chunk(request).unwrap().result
    };
    use response_apply_snapshot_chunk::Result as Applied;
    use response_offer_snapshot::Result as Offered;
    let run = |app_hash: &[u8]| {
        assert_eq!(offer(app_hash), Offered::Accept as i32);
        let applied = (0..snapshot.chunks).map(|i| apply(i, chunk(i)));
        applied.reduce(|_, last| last)
    };
    // Records of another app hash leave nothing behind.
    assert_eq!(run(&[1; 32]), Some(Applied::RejectSnapshot as i32));
    assert_eq!(restored.store().height(), 0);
    let info = app.info(RequestInfo::default()).unwrap();
    let hash = info.last_block_app_hash.clone();
    assert_eq!(run(&hash), Some(Applied::Accept as i32));
    assert_eq!(restored.info(RequestInfo::default()).unwrap(), info);
    assert_eq!(balance(&restored, 0, &to), "1000000005");

    // Each block calls the chain's own contracts, whose code came along.
    let more = send(&mut a, &to, 7);
    // A new `LocalChain` does not know the last results, so both are new.
    let (mut chain, mut second) = (go_on(&app), go_on(&restored));
    let time = START + 3 * SECOND;
    let want = chain.produce(time, vec![more.clone()]).unwrap();
    let got = second.produce(time, vec![more]).unwrap();
    assert_eq!(want.tx_results[0].code, 0);
    assert_eq!(got, want);
    drop((second, restored));

    // Without a contract's code the node does not start.
    let codes = other.path().join("wasm/state/wasm");
    let code = std::fs::read_dir(codes).unwrap().next().unwrap().unwrap();
    std::fs::remove_file(code.path()).unwrap();
    let error = NodeApp::open(other.path(), vec![]).err().unwrap();
    assert!(error.to_string().contains("Wasm code "), "{error}");
}
