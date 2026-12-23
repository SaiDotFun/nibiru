use nibiru_bft::Signer;
use nibiru_bft_types::proto::{types as pb, Message};
use nibiru_bft_types::{BlockId, PartSetHeader, Proposal, Time, Vote, VoteType};
use serde_json::Value;

use crate::test_locks::released;
use crate::{Error, FileSigner};

fn vote(height: i64, block: u8, seconds: i64) -> Vote {
    let hash = vec![block; 32];
    Vote {
        vote_type: VoteType::Prevote,
        height,
        round: 0,
        block_id: BlockId {
            hash: hash.clone().into(),
            parts: PartSetHeader {
                total: 1,
                hash: hash.into(),
            },
        },
        timestamp: Time::new(seconds, 0).unwrap(),
        validator_address: vec![1; 20].into(),
        validator_index: 0,
        signature: Default::default(),
        extension: Default::default(),
        extension_signature: Default::default(),
    }
}

/// Every answer and every state file is the Go signer's. Reloads the files
/// before each request, as after a crash.
#[test]
fn answers_like_go() {
    let vectors: Value =
        serde_json::from_str(include_str!("../testdata/signer.json")).unwrap();
    let dir = tempfile::tempdir().unwrap();
    let (key, state) = (dir.path().join("key"), dir.path().join("state"));
    std::fs::write(&key, vectors["key_file"].as_str().unwrap()).unwrap();
    std::fs::write(&state, vectors["state_file"].as_str().unwrap()).unwrap();
    let (mut signed, mut refused) = (0, 0);

    for (i, request) in
        vectors["requests"].as_array().unwrap().iter().enumerate()
    {
        let mut signer = FileSigner::load(&key, &state).unwrap();
        let chain_id = request["chain_id"].as_str().unwrap();
        let bytes = |v: &Value| hex::decode(v.as_str().unwrap()).unwrap();
        let answer = if let Some(vote) = request.get("vote") {
            let vote = pb::Vote::decode(&bytes(vote)[..]).unwrap();
            let mut vote = Vote::try_from(vote).unwrap();
            signer
                .sign_vote(chain_id, &mut vote)
                .map(|()| pb::Vote::from(&vote).encode_to_vec())
        } else {
            let data = bytes(&request["proposal"]);
            let proposal = pb::Proposal::decode(&data[..]).unwrap();
            let mut proposal = Proposal::try_from(proposal).unwrap();
            signer
                .sign_proposal(chain_id, &mut proposal)
                .map(|()| pb::Proposal::from(&proposal).encode_to_vec())
        };
        match (request.get("signed"), answer) {
            (Some(expected), Ok(answer)) => {
                assert_eq!(answer, bytes(expected), "request {i}");
                signed += 1;
            }
            (None, Err(_)) => refused += 1,
            (go, ours) => panic!("request {i}: Go {go:?}, ours {ours:?}"),
        }
        let file = std::fs::read_to_string(&state).unwrap();
        assert_eq!(file, request["state_file"], "request {i}");
        drop(signer);
        released();
    }
    assert!(
        signed > 50 && refused > 50,
        "{signed} signed, {refused} refused"
    );
}

#[test]
fn writes_the_same_key_file_as_go() {
    let vectors: Value =
        serde_json::from_str(include_str!("../testdata/signer.json")).unwrap();
    let dir = tempfile::tempdir().unwrap();
    let (key, copy) = (dir.path().join("key"), dir.path().join("copy"));
    let expected = vectors["key_file"].as_str().unwrap();
    std::fs::write(&key, expected).unwrap();
    super::write_key(&copy, &super::read_key(&key).unwrap().0).unwrap();
    assert_eq!(std::fs::read_to_string(&copy).unwrap(), expected);
    assert!(super::write_key(&copy, &super::read_key(&key).unwrap().0).is_err());
}

#[test]
fn a_new_signer_survives_a_restart() {
    let dir = tempfile::tempdir().unwrap();
    let (key, state) = (dir.path().join("key"), dir.path().join("state"));
    let mut signer = FileSigner::load_or_generate(&key, &state).unwrap();
    let mut first = vote(5, 1, 10);
    signer.sign_vote("c", &mut first).unwrap();
    let public_key = signer.public_key().unwrap();
    assert!(public_key.verify(&first.sign_bytes("c"), &first.signature));

    drop(signer);
    released();

    // A crash while writing the next state leaves a partial temporary file.
    std::fs::write(dir.path().join("state.tmp"), b"{\"height\": \"9").unwrap();
    let mut signer = FileSigner::load_or_generate(&key, &state).unwrap();
    let mut later = vote(5, 1, 20);
    signer.sign_vote("c", &mut later).unwrap();
    assert_eq!(later, first, "same signature, at the time first signed");
    signer.sign_vote("c", &mut vote(5, 2, 10)).unwrap_err();
    signer.sign_vote("c", &mut vote(4, 1, 10)).unwrap_err();
    signer.sign_vote("c", &mut vote(6, 2, 10)).unwrap();
    drop(signer);
    released();

    std::fs::remove_file(&state).unwrap();
    assert!(FileSigner::load_or_generate(&key, &state).is_err());
}

/// The state is the only record of what the missing key signed.
#[test]
fn keeps_the_state_of_a_missing_key() {
    let dir = tempfile::tempdir().unwrap();
    let (key, state) = (dir.path().join("key"), dir.path().join("state"));
    let mut signer = FileSigner::load_or_generate(&key, &state).unwrap();
    signer.sign_vote("c", &mut vote(5, 1, 10)).unwrap();
    drop(signer);
    released();
    let signed = std::fs::read(&state).unwrap();

    // A path through a file, so nothing can tell whether the key exists.
    let hidden = state.join("key");
    let result = FileSigner::load_or_generate(&hidden, &state);
    assert!(matches!(result, Err(Error::Io(_))));
    assert_eq!(std::fs::read(&state).unwrap(), signed);

    let moved = dir.path().join("moved");
    std::fs::rename(&key, &moved).unwrap();
    let result = FileSigner::load_or_generate(&key, &state);
    assert!(matches!(result, Err(Error::BadFile { .. })));
    assert_eq!(std::fs::read(&state).unwrap(), signed);
    assert!(!key.exists());

    std::fs::rename(&moved, &key).unwrap();
    released();
    let mut signer = FileSigner::load_or_generate(&key, &state).unwrap();
    signer.sign_vote("c", &mut vote(5, 2, 10)).unwrap_err();
}

#[test]
fn only_one_signer_at_a_time_opens_a_key() {
    let dir = tempfile::tempdir().unwrap();
    let (key, state) = (dir.path().join("key"), dir.path().join("state"));
    let in_use = |result: crate::Result<FileSigner>| {
        let Err(error) = result else {
            panic!("a second signer opened the key");
        };
        assert!(error.to_string().contains("another signer"), "{error}");
    };
    let first = FileSigner::load_or_generate(&key, &state).unwrap();
    in_use(FileSigner::load(&key, &state));
    in_use(FileSigner::load_or_generate(&key, &state));
    in_use(FileSigner::load(&key, &dir.path().join("other")));

    drop(first);
    released();
    let mut second = FileSigner::load(&key, &state).unwrap();
    second.sign_vote("c", &mut vote(1, 1, 10)).unwrap();
    in_use(FileSigner::load(&key, &state));
}

/// As after a crash between the first state and the key.
#[test]
fn generates_a_key_for_an_unused_state() {
    let dir = tempfile::tempdir().unwrap();
    let (key, state) = (dir.path().join("key"), dir.path().join("state"));
    drop(FileSigner::load_or_generate(&key, &state).unwrap());
    released();
    std::fs::remove_file(&key).unwrap();
    let mut signer = FileSigner::load_or_generate(&key, &state).unwrap();
    signer.sign_vote("c", &mut vote(1, 1, 10)).unwrap();
}

#[test]
fn signs_nothing_more_after_a_failed_save() {
    let dir = tempfile::tempdir().unwrap();
    let inner = dir.path().join("inner");
    std::fs::create_dir(&inner).unwrap();
    let (key, state) = (dir.path().join("key"), inner.join("state"));
    let mut signer = FileSigner::load_or_generate(&key, &state).unwrap();
    std::fs::remove_dir_all(&inner).unwrap();
    let mut unsigned = vote(1, 1, 10);
    signer.sign_vote("c", &mut unsigned).unwrap_err();
    assert!(unsigned.signature.is_empty());

    std::fs::create_dir(&inner).unwrap();
    signer.sign_vote("c", &mut vote(1, 1, 10)).unwrap_err();
    signer.sign_vote("c", &mut vote(2, 1, 10)).unwrap_err();
}
