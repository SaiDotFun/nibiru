//! Runs the program on a home directory, and uses it through its four servers.

use std::io::{BufRead, BufReader, Lines, Read};
use std::path::Path;
use std::process::{Child, ChildStdout, Command, Stdio};
use std::time::{Duration, Instant};

use base64::{prelude::BASE64_STANDARD, Engine};
use k256::ecdsa::{signature::Signer, Signature, SigningKey};
use nibiru_bft_crypto::{NodeKey, PrivateKey};
use nibiru_node_fees::bech32_address;
use nibiru_node_tx::PubKey;
use nibiru_std::proto::cosmos::bank::v1beta1::{
    MsgSend, QueryBalanceRequest, QueryBalanceResponse,
};
use nibiru_std::proto::cosmos::base::v1beta1::Coin;
use nibiru_std::proto::cosmos::tx::v1beta1::{
    mode_info, AuthInfo, Fee, ModeInfo, SignDoc, SignerInfo, TxBody, TxRaw,
};
use prost::Message;
use prost_types::Any;
use serde_json::{json, Value};
use tonic::codec::{Codec, DecodeBuf, Decoder, EncodeBuf, Encoder};

const CHAIN: &str = "nibiru-localnet-0";

struct Wallet(SigningKey);

impl Wallet {
    fn new(seed: u8) -> Self {
        Self(SigningKey::from_slice(&[seed; 32]).unwrap())
    }

    fn public(&self) -> Vec<u8> {
        let point = self.0.verifying_key().to_encoded_point(true);
        point.as_bytes().to_vec()
    }

    fn address(&self) -> String {
        let key = PubKey::Secp256k1(self.public());
        bech32_address(&nibiru_node_ante::address(&key).unwrap())
    }

    /// A transfer by account number 0.
    fn send(&self, sequence: u64, to: &str, amount: u64) -> Vec<u8> {
        let msg = MsgSend {
            from_address: self.address(),
            to_address: to.into(),
            amount: vec![coin(amount)],
        };
        let body = TxBody {
            messages: vec![any("/cosmos.bank.v1beta1.MsgSend", msg)],
            ..Default::default()
        };
        #[derive(Clone, PartialEq, Message)]
        struct Key {
            #[prost(bytes = "vec", tag = "1")]
            key: Vec<u8>,
        }
        let key = Key { key: self.public() };
        let single = mode_info::Single { mode: 1 };
        let auth = AuthInfo {
            signer_infos: vec![SignerInfo {
                public_key: Some(any("/cosmos.crypto.secp256k1.PubKey", key)),
                mode_info: Some(ModeInfo {
                    sum: Some(mode_info::Sum::Single(single)),
                }),
                sequence,
            }],
            fee: Some(Fee {
                amount: vec![coin(5_000)],
                gas_limit: 200_000,
                ..Default::default()
            }),
            ..Default::default()
        };
        let doc = SignDoc {
            body_bytes: body.encode_to_vec().into(),
            auth_info_bytes: auth.encode_to_vec().into(),
            chain_id: CHAIN.into(),
            account_number: 0,
        };
        let signature: Signature = self.0.sign(&doc.encode_to_vec());
        TxRaw {
            body_bytes: doc.body_bytes,
            auth_info_bytes: doc.auth_info_bytes,
            signatures: vec![signature.to_bytes().to_vec().into()],
        }
        .encode_to_vec()
    }
}

fn any(type_url: &str, message: impl Message) -> Any {
    Any {
        type_url: type_url.into(),
        value: message.encode_to_vec(),
    }
}

fn coin(amount: u64) -> Coin {
    Coin {
        denom: "unibi".into(),
        amount: amount.to_string(),
    }
}

/// Writes a home without data. The system chooses the ports.
fn write_home(home: &Path, chain_id: &str, accounts: &[&Wallet]) {
    let account = |(number, wallet): (usize, &&Wallet)| {
        json!({
            "@type": "/cosmos.auth.v1beta1.BaseAccount",
            "address": wallet.address(), "pub_key": null,
            "account_number": number.to_string(), "sequence": "0",
        })
    };
    let balance = |wallet: &&Wallet| {
        let coins = json!([{ "denom": "unibi", "amount": "1000000000" }]);
        json!({ "address": wallet.address(), "coins": coins })
    };
    let accounts_json: Vec<_> =
        accounts.iter().enumerate().map(account).collect();
    let balances: Vec<_> = accounts.iter().map(balance).collect();
    let key = PrivateKey::from_seed([3; 32]);
    let public = json!({
        "type": "tendermint/PubKeyEd25519",
        "value": BASE64_STANDARD.encode(key.public().0),
    });
    let everybody = json!({ "permission": "Everybody", "addresses": [] });
    let genesis = json!({
        "genesis_time": "2024-01-01T00:00:00Z",
        "chain_id": chain_id,
        "validators": [{ "pub_key": public, "power": "10", "name": "" }],
        "app_state": {
            "auth": {
                "params": {
                    "max_memo_characters": "256", "tx_sig_limit": "7",
                    "tx_size_cost_per_byte": "10",
                    "sig_verify_cost_ed25519": "590",
                    "sig_verify_cost_secp256k1": "1000",
                },
                "accounts": accounts_json,
            },
            "bank": {
                "params": { "send_enabled": [], "default_send_enabled": true },
                "balances": balances, "supply": [], "denom_metadata": [],
                "send_enabled": [], "wei_balances": [],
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
    let config = home.join("config");
    std::fs::create_dir(&config).unwrap();
    NodeKey(key)
        .save(&config.join("priv_validator_key.json"))
        .unwrap();
    for (name, text) in [
        ("genesis.json", genesis.to_string()),
        (
            "config.toml",
            "[rpc]\nladdr = 'tcp://127.0.0.1:0'\n\
             [consensus]\ntimeout_commit = '50ms'"
                .into(),
        ),
        (
            "app.toml",
            "minimum-gas-prices = '0.025unibi'\n\
             [grpc]\naddress = '127.0.0.1:0'\n\
             [api]\naddress = 'tcp://127.0.0.1:0'\n\
             [json-rpc]\nenable = true\naddress = '127.0.0.1:0'\n\
             ws-address = '127.0.0.1:0'"
                .into(),
        ),
    ] {
        std::fs::write(config.join(name), text).unwrap();
    }
}

fn program(home: &Path) -> Command {
    let mut command = Command::new(env!("CARGO_BIN_EXE_nibirud"));
    command.arg(home).stdout(Stdio::piped());
    command
}

struct Running {
    process: Child,
    output: Lines<BufReader<ChildStdout>>,
    height: i64,
    rpc: String,
    grpc: String,
    rest: String,
    ethereum: String,
}

/// A test that fails leaves no process behind.
impl Drop for Running {
    fn drop(&mut self) {
        let _ = self.process.kill();
        let _ = self.process.wait();
    }
}

impl Running {
    fn start(home: &Path) -> Self {
        let mut process = program(home).spawn().unwrap();
        let output = process.stdout.take().unwrap();
        let mut output = BufReader::new(output).lines();
        let mut next = |name: &str| {
            let line = output.next().expect("the node started").unwrap();
            line.strip_prefix(name).expect(name).to_string()
        };
        Self {
            height: next("started at height ").parse().unwrap(),
            rpc: next("rpc "),
            grpc: next("grpc "),
            rest: next("rest "),
            ethereum: next("ethereum "),
            process,
            output,
        }
    }

    /// Sends SIGTERM, and returns the height that the node ended at.
    fn stop(mut self) -> i64 {
        let id = self.process.id().to_string();
        let sent = Command::new("kill").args(["-s", "TERM", &id]).status();
        assert!(sent.unwrap().success());
        let line = self.output.next().unwrap().unwrap();
        assert!(self.process.wait().unwrap().success());
        let height = line.strip_prefix("stopped at height ").unwrap();
        height.parse().unwrap()
    }

    fn rpc(&self, call: &str) -> Value {
        get(&format!("http://{}/{call}", self.rpc))["result"].take()
    }

    fn balance(&self, address: &str) -> String {
        let answer = get(&format!(
            "http://{}/cosmos/bank/v1beta1/balances/{address}/by_denom\
             ?denom=unibi",
            self.rest
        ));
        answer["balance"]["amount"].as_str().unwrap().into()
    }

    /// Sends a transaction and waits until the balance is `expected`.
    fn send(&self, tx: &[u8], address: &str, expected: &str) {
        let tx = hex::encode(tx);
        let sent = self.rpc(&format!("broadcast_tx_sync?tx=0x{tx}"));
        assert_eq!(sent["code"], 0, "{sent}");
        let end = Instant::now() + Duration::from_secs(20);
        while self.balance(address) != expected {
            assert!(Instant::now() < end, "{}", self.balance(address));
            std::thread::sleep(Duration::from_millis(20));
        }
    }
}

fn get(url: &str) -> Value {
    // An RPC error has the status 500 too, and its reason is in the body.
    let request = ureq::get(url).config().http_status_as_error(false).build();
    let mut answer = request.call().unwrap();
    let text = answer.body_mut().read_to_string().unwrap();
    serde_json::from_str(&text).unwrap()
}

#[test]
fn goes_on_where_it_stopped() {
    let home = tempfile::tempdir().unwrap();
    let (a, b) = (Wallet::new(1), Wallet::new(2).address());
    write_home(home.path(), CHAIN, &[&a]);

    let node = Running::start(home.path());
    assert_eq!(node.height, 0);
    node.send(&a.send(0, &b, 5), &b, "5");
    let height = node.stop();
    assert!(height > 0);

    let node = Running::start(home.path());
    assert_eq!(node.height, height);
    assert_eq!(node.balance(&b), "5");
    node.send(&a.send(1, &b, 7), &b, "12");
    assert!(node.stop() > height);
}

/// Checks the ways to find a transaction whose effect is visible already.
fn assert_found(node: &Running, tx: &[u8]) {
    let hash = hex::encode_upper(nibiru_node_rpc::tx_hash(tx));
    let found = node.rpc(&format!("tx?hash=0x{hash}&prove=true"));
    assert_eq!(found["hash"], hash);
    assert_eq!(found["tx"], BASE64_STANDARD.encode(tx));
    assert_eq!(found["proof"]["data"], found["tx"]);
    let height = found["height"].as_str().unwrap();

    // CosmJS sends its arguments in the body.
    let search = |method: &str, query: String| -> Value {
        let params = json!({ "query": query, "page": "1", "per_page": "9" });
        let call = json!({
            "jsonrpc": "2.0", "id": 1, "method": method, "params": params,
        });
        let mut answer = ureq::post(format!("http://{}", node.rpc))
            .header("Content-Type", "application/json")
            .send(call.to_string())
            .unwrap();
        let text = answer.body_mut().read_to_string().unwrap();
        let mut answer: Value = serde_json::from_str(&text).unwrap();
        assert_eq!(answer["error"], Value::Null, "{query}: {answer}");
        answer["result"].take()
    };
    let one = search("tx_search", format!("tx.hash='{hash}'"));
    assert_eq!(one["total_count"], "1");
    assert_eq!(one["txs"][0]["tx_result"], found["tx_result"]);
    let blocks = search("block_search", format!("block.height={height}"));
    assert_eq!(blocks["blocks"][0]["block"]["header"]["height"], height);

    let rest = get(&format!(
        "http://{}/cosmos/tx/v1beta1/txs/{hash}",
        node.rest
    ));
    assert_eq!(rest["tx_response"]["height"], height);
    assert_eq!(rest["tx_response"]["code"], 0);
}

#[test]
fn an_index_that_lags_catches_up_at_the_start() {
    let home = tempfile::tempdir().unwrap();
    let (a, b) = (Wallet::new(1), Wallet::new(2).address());
    write_home(home.path(), CHAIN, &[&a]);
    let (first, second) = (a.send(0, &b, 5), a.send(1, &b, 7));
    let index = home.path().join("rust-data/index");
    let old = home.path().join("old");

    let node = Running::start(home.path());
    assert_eq!(node.rpc("status")["node_info"]["other"]["tx_index"], "on");
    node.send(&first, &b, "5");
    assert_found(&node, &first);
    node.stop();
    let copied = Command::new("cp").arg("-r").args([&index, &old]).status();
    assert!(copied.unwrap().success());

    let node = Running::start(home.path());
    node.send(&second, &b, "12");
    assert_found(&node, &second);
    node.stop();

    // As after a stop before the index was written.
    std::fs::remove_dir_all(&index).unwrap();
    std::fs::rename(&old, &index).unwrap();
    let node = Running::start(home.path());
    assert_found(&node, &first);
    assert_found(&node, &second);
    node.stop();

    std::fs::remove_dir_all(&index).unwrap();
    let node = Running::start(home.path());
    assert_found(&node, &first);
    assert_found(&node, &second);
    node.stop();
}

#[test]
fn answers_on_its_four_servers() {
    let home = tempfile::tempdir().unwrap();
    let a = Wallet::new(1);
    write_home(home.path(), CHAIN, &[&a]);
    let node = Running::start(home.path());
    // The servers may be there before the first block.
    let latest = |node: &Running| {
        let status = node.rpc("status");
        let height = &status["sync_info"]["latest_block_height"];
        assert_eq!(status["node_info"]["network"], CHAIN);
        assert_eq!(status["node_info"]["moniker"], "anonymous");
        assert_eq!(status["validator_info"]["voting_power"], "10");
        height.as_str().unwrap().parse::<u64>().unwrap()
    };
    while latest(&node) == 0 {
        std::thread::sleep(Duration::from_millis(20));
    }

    assert_eq!(node.balance(&a.address()), "1000000000");

    let request = QueryBalanceRequest {
        address: a.address(),
        denom: "unibi".into(),
    };
    let path = "/cosmos.bank.v1beta1.Query/Balance";
    let answer = ask_grpc(&node.grpc, path, request.encode_to_vec());
    let answer = QueryBalanceResponse::decode(&answer[..]).unwrap();
    assert_eq!(answer.balance.unwrap().amount, "1000000000");

    let ethereum = |method: &str| -> Value {
        let call = json!({ "jsonrpc": "2.0", "id": 1, "method": method });
        let mut answer = ureq::post(format!("http://{}", node.ethereum))
            .header("Content-Type", "application/json")
            .send(call.to_string())
            .unwrap();
        let text = answer.body_mut().read_to_string().unwrap();
        let mut answer: Value = serde_json::from_str(&text).unwrap();
        assert_eq!(answer["error"], Value::Null, "{method}: {answer}");
        answer["result"].take()
    };
    assert_eq!(ethereum("eth_chainId"), "0x1b12");
    assert_eq!(ethereum("eth_syncing"), false);
    node.stop();
}

/// Why the program ends with 1, without a signal.
fn refusal(home: &Path) -> String {
    let mut process = program(home).stderr(Stdio::piped()).spawn().unwrap();
    let mut why = String::new();
    let errors = process.stderr.as_mut().unwrap();
    errors.read_to_string(&mut why).unwrap();
    assert_eq!(process.wait().unwrap().code(), Some(1), "{why}");
    why
}

/// Makes the node of a home follow a peer, and accept peers at `laddr`.
fn follow(home: &Path, laddr: &str, peer: &str) {
    let config = format!(
        "[rpc]\nladdr = 'tcp://127.0.0.1:0'\n\
         [p2p]\nladdr = 'tcp://{laddr}'\npersistent_peers = '{peer}'"
    );
    std::fs::write(home.join("config/config.toml"), config).unwrap();
}

/// Makes it follow a peer that does not answer. It still serves its own blocks.
fn follow_nobody(home: &Path, laddr: &str) {
    follow(home, laddr, &format!("{}@127.0.0.1:1", "ab".repeat(20)));
}

#[test]
fn a_follower_serves_what_it_has_and_takes_no_transactions() {
    let home = tempfile::tempdir().unwrap();
    let (a, b) = (Wallet::new(1), Wallet::new(2).address());
    write_home(home.path(), CHAIN, &[&a]);
    let node = Running::start(home.path());
    node.send(&a.send(0, &b, 5), &b, "5");
    let height = node.stop();

    follow_nobody(home.path(), "127.0.0.1:0");
    let node = Running::start(home.path());
    assert_eq!(node.height, height);
    assert_eq!(node.balance(&b), "5");
    assert_eq!(node.rpc("status")["sync_info"]["catching_up"], true);
    assert_eq!(node.rpc("net_info")["n_peers"], "0");
    assert_eq!(node.rpc("num_unconfirmed_txs")["total"], "0");
    let tx = hex::encode(a.send(1, &b, 7));
    let url = format!("http://{}/broadcast_tx_sync?tx=0x{tx}", node.rpc);
    let error = get(&url)["error"].to_string();
    assert!(error.contains("only follows the chain"), "{error}");
    assert_eq!(node.stop(), height);
}

/// Waits until `node` has the block, and returns that block.
fn block(node: &Running, height: i64) -> Value {
    let end = Instant::now() + Duration::from_secs(30);
    loop {
        let found = node.rpc(&format!("block?height={height}"));
        if found.is_object() {
            return found;
        }
        assert!(Instant::now() < end, "no block {height}");
        std::thread::sleep(Duration::from_millis(50));
    }
}

/// One home makes blocks alone and then serves them, the other follows it.
#[test]
fn follows_another_nibirud() {
    let (from, to) =
        (tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap());
    let (a, b) = (Wallet::new(1), Wallet::new(2).address());
    write_home(from.path(), CHAIN, &[&a]);
    write_home(to.path(), CHAIN, &[&a]);
    let config = from.path().join("config/config.toml");
    let alone = std::fs::read(&config).unwrap();
    let port = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let laddr = port.local_addr().unwrap().to_string();
    drop(port);

    let mut next = 1;
    for (sequence, amount, balance) in [(0, 5, "5"), (1, 7, "12")] {
        std::fs::write(&config, &alone).unwrap();
        let node = Running::start(from.path());
        node.send(&a.send(sequence, &b, amount), &b, balance);
        // The follower lacks the last block, which has no successor.
        let sent = node.rpc("status")["sync_info"]["latest_block_height"]
            .as_str()
            .unwrap()
            .parse::<i64>()
            .unwrap();
        block(&node, sent + 2);
        let last = node.stop() - 1;

        follow_nobody(from.path(), &laddr);
        let served = Running::start(from.path());
        let key = from.path().join("config/node_key.json");
        let id = hex::encode(NodeKey::load(&key).unwrap().0.public().address());
        follow(to.path(), "127.0.0.1:0", &format!("{id}@{laddr}"));
        let node = Running::start(to.path());
        assert!(node.height >= next - 1);
        block(&node, last);
        for height in next..=last {
            assert_eq!(block(&node, height), block(&served, height));
            let results = format!("block_results?height={height}");
            assert_eq!(node.rpc(&results), served.rpc(&results));
        }
        assert_eq!(node.balance(&b), balance);
        assert_eq!(node.rpc("net_info")["n_peers"], "1");
        assert_eq!(node.stop(), last);
        next = last + 1;
        served.stop();
    }

    // With another state its application disagrees with the chain.
    let other = tempfile::tempdir().unwrap();
    write_home(other.path(), CHAIN, &[&a, &Wallet::new(3)]);
    let served = Running::start(from.path());
    std::fs::copy(
        to.path().join("config/config.toml"),
        other.path().join("config/config.toml"),
    )
    .unwrap();
    let why = refusal(other.path());
    assert!(why.contains("after block 1: "), "{why}");
    assert!(why.contains("wrong AppHash"), "{why}");
    served.stop();
}

#[test]
fn a_follower_whose_index_refuses_ends() {
    let home = tempfile::tempdir().unwrap();
    let a = Wallet::new(1);
    write_home(home.path(), CHAIN, &[&a]);
    Running::start(home.path()).stop();
    let old = home.path().join("old");
    let data = home.path().join("rust-data");
    let copied = Command::new("cp").arg("-r").args([&data, &old]).status();
    assert!(copied.unwrap().success());
    // An index that is ahead of the blocks.
    let b = Wallet::new(2).address();
    let node = Running::start(home.path());
    node.send(&a.send(0, &b, 5), &b, "5");
    node.stop();
    std::fs::remove_dir_all(old.join("index")).unwrap();
    std::fs::rename(data.join("index"), old.join("index")).unwrap();
    std::fs::remove_dir_all(&data).unwrap();
    std::fs::rename(&old, &data).unwrap();

    follow_nobody(home.path(), "127.0.0.1:0");
    let why = refusal(home.path());
    assert!(why.contains("Delete the index"), "{why}");
}

#[test]
fn refuses_a_chain_that_is_not_a_localnet() {
    let home = tempfile::tempdir().unwrap();
    write_home(home.path(), "nibiru-testnet-2", &[&Wallet::new(1)]);
    let why = refusal(home.path());
    assert!(why.contains("nibiru-testnet-2"), "{why}");
    assert!(!home.path().join("rust-data").exists());
}

/// Sends an encoded request and returns the encoded response.
fn ask_grpc(address: &str, path: &str, request: Vec<u8>) -> Vec<u8> {
    let runtime = tokio::runtime::Runtime::new().unwrap();
    runtime.block_on(async {
        let url = format!("http://{address}");
        let endpoint = tonic::transport::Endpoint::new(url).unwrap();
        let channel = endpoint.connect().await.unwrap();
        let mut client = tonic::client::Grpc::new(channel);
        client.ready().await.unwrap();
        let request = tonic::Request::new(request);
        let path = path.parse().unwrap();
        client.unary(request, path, Raw).await.unwrap().into_inner()
    })
}

#[derive(Default)]
struct Raw;

impl Codec for Raw {
    type Encode = Vec<u8>;
    type Decode = Vec<u8>;
    type Encoder = Self;
    type Decoder = Self;
    fn encoder(&mut self) -> Self {
        Self
    }
    fn decoder(&mut self) -> Self {
        Self
    }
}

impl Encoder for Raw {
    type Item = Vec<u8>;
    type Error = tonic::Status;
    fn encode(
        &mut self,
        item: Vec<u8>,
        buffer: &mut EncodeBuf<'_>,
    ) -> Result<(), tonic::Status> {
        prost::bytes::BufMut::put_slice(buffer, &item);
        Ok(())
    }
}

impl Decoder for Raw {
    type Item = Vec<u8>;
    type Error = tonic::Status;
    fn decode(
        &mut self,
        buffer: &mut DecodeBuf<'_>,
    ) -> Result<Option<Vec<u8>>, tonic::Status> {
        let size = prost::bytes::Buf::remaining(buffer);
        let bytes = prost::bytes::Buf::copy_to_bytes(buffer, size);
        Ok(Some(bytes.to_vec()))
    }
}
