//! Against a Go server with the RPC encoding of `bft/rpc`, and compared with
//! Go's light client on the same chain (`testdata/golight`).

use super::*;
use std::io::{BufRead, BufReader};
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Mutex};
use std::time::{SystemTime, UNIX_EPOCH};

use nibiru_bft_types::proto::{state as state_pb, types as pb, Message};
use nibiru_bft_types::{State, Time};

use crate::{Client, Options, Trust};

fn now() -> Time {
    let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap();
    Time::from_unix_nanos(now.as_nanos().try_into().unwrap())
}

/// Ends when dropped, because its input closes.
struct GoServer {
    _process: Child,
    info: Info,
}

#[derive(Deserialize)]
struct Info {
    urls: Vec<String>,
    hash: String,
    asked: Vec<i64>,
    state: String,
    commit: String,
}

fn start_go() -> GoServer {
    let mut process = Command::new("go")
        .args(["run", "./node/crates/bft-light/testdata/golight", "serve"])
        .current_dir(Path::new(env!("CARGO_MANIFEST_DIR")).join("../../.."))
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .expect("this test needs `go`");
    let mut line = String::new();
    let stdout = process.stdout.take().unwrap();
    BufReader::new(stdout).read_line(&mut line).unwrap();
    GoServer {
        info: serde_json::from_str(&line)
            .expect("golight failed, see its output"),
        _process: process,
    }
}

/// Notes the heights that the client asks for.
struct Recorder(RpcProvider, Arc<Mutex<Vec<i64>>>);

impl Provider for Recorder {
    fn name(&self) -> &str {
        self.0.name()
    }
    fn light_block(
        &self,
        height: Option<i64>,
    ) -> Result<LightBlock, ProviderError> {
        self.1.lock().unwrap().push(height.unwrap_or(0));
        self.0.light_block(height)
    }
    fn consensus_params(
        &self,
        height: i64,
    ) -> Result<ConsensusParams, ProviderError> {
        self.0.consensus_params(height)
    }
}

#[test]
fn follows_a_go_chain_like_go() {
    let go = start_go();
    let connect = || {
        let asked = Arc::new(Mutex::new(vec![]));
        let primary = RpcProvider::new(&go.info.urls[0]);
        // Also without a scheme.
        let url = go.info.urls[1].strip_prefix("http://").unwrap();
        let providers: Vec<Box<dyn Provider>> = vec![
            Box::new(Recorder(primary, asked.clone())),
            Box::new(RpcProvider::new(url)),
        ];
        let trust = Trust {
            height: 1,
            hash: hex::decode(&go.info.hash).unwrap().into(),
        };
        let options = Options::new(Duration::from_secs(24 * 3600));
        (
            Client::new("light", options, trust, providers).unwrap(),
            asked,
        )
    };

    let (mut client, asked) = connect();
    client.block(60, now()).unwrap();
    assert_eq!(*asked.lock().unwrap(), go.info.asked);
    assert!(go.info.asked.len() > 5, "the test needs steps in between");

    let (mut client, _) = connect();
    let (mut state, commit) = client.state(40, 1, now()).unwrap();
    let bytes = hex::decode(&go.info.state).unwrap();
    let want = state_pb::State::decode(&bytes[..]).unwrap();
    let want = State::try_from(want).unwrap();
    state.software = want.software.clone();
    assert_eq!(state, want);
    let bytes = hex::decode(&go.info.commit).unwrap();
    assert_eq!(pb::Commit::from(&commit).encode_to_vec(), bytes);
}

#[test]
fn tells_why_a_block_is_missing() {
    let go = start_go();
    let provider = RpcProvider::new(&go.info.urls[0]);
    let missing = |height| provider.light_block(Some(height)).unwrap_err();
    assert_eq!(missing(61), ProviderError::HeightTooHigh);
    assert_eq!(missing(0), ProviderError::NotFound);
    let latest = provider.light_block(None).unwrap();
    assert_eq!(latest.signed_header.header.height, 60);
    latest.validate("light").unwrap();

    let nobody = RpcProvider::new("127.0.0.1:1");
    let result = nobody.light_block(None);
    assert!(matches!(result, Err(ProviderError::NoResponse(_))));
}
