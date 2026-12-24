//! Tests with a live Go signer from `bft/privval`. They need `go`.

use std::path::Path;
use std::process::{Child, Command, Stdio};

use nibiru_bft_types::{BlockId, PartSetHeader, Time, VoteType};

use super::*;
use crate::test_locks::spawn;

const CHAIN: &str = "remote-1";

/// Dropping it closes its standard input, which ends it.
struct GoSigner(Child);

impl Drop for GoSigner {
    fn drop(&mut self) {
        drop(self.0.stdin.take());
        let _ = self.0.wait();
    }
}

fn start_go(address: &str, state: &Path) -> GoSigner {
    let repo = concat!(env!("CARGO_MANIFEST_DIR"), "/../../..");
    let mut go = Command::new("go");
    go.args(["run", "./node/crates/bft-wal/testdata/signer", address])
        .arg(state)
        .current_dir(repo)
        .stdin(Stdio::piped());
    let process = spawn(&mut go).expect("these tests need `go`");
    GoSigner(process)
}

/// Waits while Go compiles.
fn wait_for_key(signer: &mut RemoteSigner) -> PublicKey {
    let start = Instant::now();
    loop {
        match signer.public_key() {
            Ok(key) => return key,
            Err(e) if start.elapsed() > Duration::from_secs(300) => {
                panic!("no answer: {e}")
            }
            Err(_) => {}
        }
    }
}

fn block_id(block: u8) -> BlockId {
    let hash = vec![block; 32];
    BlockId {
        hash: hash.clone().into(),
        parts: PartSetHeader {
            total: 1,
            hash: hash.into(),
        },
    }
}

fn vote(height: i64, block: u8, seconds: i64) -> Vote {
    Vote {
        vote_type: VoteType::Precommit,
        height,
        round: 0,
        block_id: block_id(block),
        timestamp: Time::new(seconds, 5).unwrap(),
        validator_address: vec![1; 20].into(),
        validator_index: 0,
        signature: Default::default(),
        extension: b"extension".to_vec().into(),
        extension_signature: Default::default(),
    }
}

fn signs_like_a_local_signer(mut signer: RemoteSigner, address: &str) {
    let dir = tempfile::tempdir().unwrap();
    let state = dir.path().join("state");
    let go = start_go(address, &state);
    let key = wait_for_key(&mut signer);

    let mut proposal = Proposal {
        height: 1,
        round: 0,
        pol_round: -1,
        block_id: block_id(1),
        timestamp: Time::new(10, 0).unwrap(),
        signature: Default::default(),
    };
    signer.sign_proposal(CHAIN, &mut proposal).unwrap();
    assert!(key.verify(&proposal.sign_bytes(CHAIN), &proposal.signature));

    let mut first = vote(1, 1, 10);
    signer.sign_vote(CHAIN, &mut first).unwrap();
    assert!(key.verify(&first.sign_bytes(CHAIN), &first.signature));
    first.verify_extension(CHAIN, &key).unwrap();

    // Longer than the Go signer waits for a request.
    std::thread::sleep(ANSWER_TIME + Duration::from_secs(1));
    let mut again = vote(1, 1, 20);
    signer.sign_vote(CHAIN, &mut again).unwrap();
    assert_eq!(again, first, "same signature, at the time first signed");

    // A refusal comes at once and changes nothing.
    let start = Instant::now();
    let mut other = vote(1, 2, 10);
    signer.sign_vote(CHAIN, &mut other).unwrap_err();
    assert_eq!(other, vote(1, 2, 10));
    signer
        .sign_vote("another chain", &mut vote(2, 1, 10))
        .unwrap_err();
    assert!(start.elapsed() < Duration::from_secs(2));

    // The signer restarts.
    drop(go);
    let _go = start_go(address, &state);
    assert_eq!(wait_for_key(&mut signer), key);
    signer.sign_vote(CHAIN, &mut vote(1, 2, 10)).unwrap_err();
    signer.sign_vote(CHAIN, &mut vote(2, 1, 10)).unwrap();
}

#[test]
fn signs_over_tcp() {
    let signer = RemoteSigner::listen("tcp://127.0.0.1:0", CHAIN).unwrap();
    let address = signer.address().unwrap().to_string();
    signs_like_a_local_signer(signer, &address);
}

#[test]
fn signs_over_a_unix_socket() {
    let dir = tempfile::tempdir().unwrap();
    let address = format!("unix://{}", dir.path().join("socket").display());
    // A second start finds the socket of the first.
    drop(RemoteSigner::listen(&address, CHAIN).unwrap());
    let signer = RemoteSigner::listen(&address, CHAIN).unwrap();
    signs_like_a_local_signer(signer, &address);
}

#[test]
fn gives_up_without_a_signer() {
    let mut signer = RemoteSigner::listen("127.0.0.1:0", CHAIN).unwrap();
    let start = Instant::now();
    signer.public_key().unwrap_err();
    assert!(start.elapsed() < GIVE_UP + CONNECT_TIME * 2);
    assert!(RemoteSigner::listen("http://127.0.0.1:0", CHAIN).is_err());
}
