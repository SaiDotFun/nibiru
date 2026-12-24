use nibiru_bft_types::merkle::Proof;

use super::*;

const HASH: &[u8] = b"add_more_exclamation_marks_code-";

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

/// TestConsMsgsVectors: the bytes that Go nodes send.
#[test]
fn encodes_like_the_go_engine() {
    let hash = Bytes::from_static(HASH);
    let header = PartSetHeader {
        total: 1,
        hash: hash.clone(),
    };
    let block_id = BlockId {
        hash: hash.clone(),
        parts: header.clone(),
    };
    let timestamp = Time::new(1_535_630_400, 0).unwrap();
    let step = NewRoundStep {
        height: 1,
        round: 1,
        step: Step::NewHeight,
        seconds_since_start: 1,
        last_commit_round: 1,
    };
    let part = Part {
        index: 1,
        bytes: Bytes::from_static(b"test"),
        proof: Proof {
            total: 1,
            index: 1,
            leaf_hash: hash,
            aunts: vec![],
        },
    };
    let proposal = Proposal {
        height: 1,
        round: 1,
        pol_round: 1,
        block_id: block_id.clone(),
        timestamp,
        signature: Bytes::from_static(b"add_more_exclamation"),
    };
    let vote = Vote {
        vote_type: VoteType::Precommit,
        height: 1,
        round: 0,
        block_id: block_id.clone(),
        timestamp,
        validator_address: Bytes::from_static(b"add_more_exclamation"),
        validator_index: 1,
        signature: Bytes::new(),
        extension: Bytes::new(),
        extension_signature: Bytes::new(),
    };
    let extended = Vote {
        extension: Bytes::from_static(b"extension"),
        ..vote.clone()
    };
    let vote_type = VoteType::Prevote;
    let (height, round, parts, votes) =
        (1, 1, BitArray::new(1), BitArray::new(1));

    // Whether a peer may send it. Go's vectors skip some of the checks.
    let cases = [
        (true, Message::NewRoundStep(step), "0a0a08011001180120012801"),
        (true, Message::NewValidBlock { height, round, header, parts, is_commit: false }, "1231080110011a24080112206164645f6d6f72655f6578636c616d6174696f6e5f6d61726b735f63\
         6f64652d22050801120100"),
        (true, Message::Proposal(proposal), "1a720a7008201001180120012a480a206164645f6d6f72655f6578636c616d6174696f6e5f6d6172\
         6b735f636f64652d1224080112206164645f6d6f72655f6578636c616d6174696f6e5f6d61726b73\
         5f636f64652d320608c0b89fdc053a146164645f6d6f72655f6578636c616d6174696f6e"),
        (false, Message::ProposalPol { height, pol_round: 1, votes: BitArray::new(0) }, "2206080110011a00"),
        (true, Message::BlockPart { height, round, part }, "2a36080110011a3008011204746573741a26080110011a206164645f6d6f72655f6578636c616d61\
         74696f6e5f6d61726b735f636f64652d"),
        (false, Message::Vote(vote), "32700a6e0802100122480a206164645f6d6f72655f6578636c616d6174696f6e5f6d61726b735f63\
         6f64652d1224080112206164645f6d6f72655f6578636c616d6174696f6e5f6d61726b735f636f64\
         652d2a0608c0b89fdc0532146164645f6d6f72655f6578636c616d6174696f6e3801"),
        (false, Message::Vote(extended), "327b0a790802100122480a206164645f6d6f72655f6578636c616d6174696f6e5f6d61726b735f63\
         6f64652d1224080112206164645f6d6f72655f6578636c616d6174696f6e5f6d61726b735f636f64\
         652d2a0608c0b89fdc0532146164645f6d6f72655f6578636c616d6174696f6e38014a0965787465\
         6e73696f6e"),
        (true, Message::HasVote { height, round, vote_type, index: 1 }, "3a080801100118012001"),
        (
            true,
            Message::HasVote { height: i64::MAX, round: i32::MAX, vote_type, index: i32::MAX },
            "3a1808ffffffffffffffff7f10ffffffff07180120ffffffff07",
        ),
        (
            true,
            Message::VoteSetMaj23 { height, round, vote_type, block_id: block_id.clone() },
            "425008011001180122480a206164645f6d6f72655f6578636c616d6174696f6e5f6d61726b735f63\
         6f64652d1224080112206164645f6d6f72655f6578636c616d6174696f6e5f6d61726b735f636f64\
         652d",
        ),
        (true, Message::VoteSetBits { height, round, vote_type, block_id, votes }, "4a5708011001180122480a206164645f6d6f72655f6578636c616d6174696f6e5f6d61726b735f63\
         6f64652d1224080112206164645f6d6f72655f6578636c616d6174696f6e5f6d61726b735f636f64\
         652d2a050801120100"),
    ];
    for (valid, message, want) in cases {
        let bytes = message.encode();
        assert_eq!(hex(&bytes), want, "{message:?}");
        match Message::decode(bytes) {
            Ok(decoded) => assert!(valid && decoded == message, "{decoded:?}"),
            Err(e) => assert!(!valid, "{message:?}: {e}"),
        }
    }
}

/// The ValidateBasic tables of `reactor_test.go`.
#[test]
fn refuses_invalid_messages() {
    use pb::message::Sum;
    let refused = |sum| {
        Message::decode(pb::Message { sum }.encode_to_vec().into()).is_err()
    };
    let bits = |bits, words| proto::libs::bits::BitArray {
        bits,
        elems: vec![0; words],
    };

    assert!(refused(None));
    assert!(Message::decode(Bytes::from_static(&[0xff])).is_err());

    let step = |height, round, step, last_commit_round| {
        refused(Some(Sum::NewRoundStep(pb::NewRoundStep {
            height,
            round,
            step,
            seconds_since_start_time: -5,
            last_commit_round,
        })))
    };
    assert!(!step(0, 0, 1, 1) && !step(0, 0, 8, -1));
    assert!(step(-1, 0, 1, 1) && step(0, -1, 1, 1) && step(0, 0, 1, -2));
    assert!(step(0, 0, 0, 1) && step(0, 0, 9, 1) && step(0, 0, 257, 1));

    let block = |total, parts| {
        refused(Some(Sum::NewValidBlock(pb::NewValidBlock {
            height: 1,
            round: 0,
            block_part_set_header: Some(proto::types::PartSetHeader {
                total,
                hash: Bytes::from_static(HASH),
            }),
            block_parts: Some(parts),
            is_commit: false,
        })))
    };
    assert!(!block(1, bits(1, 1)) && !block(1601, bits(1601, 26)));
    assert!(
        block(0, bits(0, 0))
            && block(2, bits(1, 1))
            && block(1602, bits(1602, 26))
    );
    assert!(block(1, bits(1, 2)) && block(1, bits(-1, 0)));

    let pol = |votes| {
        refused(Some(Sum::ProposalPol(pb::ProposalPol {
            height: 1,
            proposal_pol_round: 1,
            proposal_pol: Some(votes),
        })))
    };
    assert!(
        !pol(bits(10_000, 157)) && pol(bits(10_001, 157)) && pol(bits(0, 0))
    );

    let has = |height, round, r#type, index| {
        refused(Some(Sum::HasVote(pb::HasVote {
            height,
            round,
            r#type,
            index,
        })))
    };
    assert!(!has(0, 0, 1, 0) && !has(0, 0, 2, 0));
    assert!(
        has(-1, 0, 1, 0)
            && has(0, -1, 1, 0)
            && has(0, 0, 3, 0)
            && has(0, 0, 1, -1)
    );
}

/// TestNewRoundStepMessageValidateHeight.
#[test]
fn the_last_commit_round_fits_the_height() {
    let ok = |height, last_commit_round| {
        let step = Step::NewHeight;
        NewRoundStep {
            height,
            round: 0,
            step,
            seconds_since_start: 0,
            last_commit_round,
        }
        .validate_height(10)
        .is_ok()
    };
    assert!(ok(10, -1) && ok(11, 0));
    assert!(!ok(9, -1) && !ok(10, 0) && !ok(11, -1));
}

/// A peer can pad a message with fields that we do not know.
#[test]
fn a_decoded_field_does_not_keep_the_message_in_memory() {
    let proof = Proof {
        total: 1,
        index: 0,
        leaf_hash: vec![1; 32].into(),
        aunts: vec![],
    };
    let part = Part {
        index: 0,
        bytes: vec![7; 100].into(),
        proof,
    };
    let mut bytes = Message::BlockPart {
        height: 1,
        round: 0,
        part,
    }
    .encode()
    .to_vec();
    // Field 100 with 1000 bytes.
    bytes.extend([0xa2, 0x06, 0xe8, 0x07]);
    bytes.extend([0; 1000]);
    let bytes = Bytes::from(bytes);
    let Ok(Message::BlockPart { part, .. }) = Message::decode(bytes.clone())
    else {
        panic!("not a block part");
    };
    assert!(!bytes.as_ptr_range().contains(&part.bytes.as_ptr()));
}

/// See `bft-proto/testdata/messages` for the format.
#[test]
fn accepts_the_messages_that_go_accepts() {
    let lines = include_str!("../../bft-proto/testdata/messages.txt");
    let (mut accepted, mut refused) = (0, 0);
    for line in lines.lines() {
        let mut fields = line.splitn(4, ' ');
        let mut field = || fields.next().unwrap();
        let (reactor, outcome) = (field(), field());
        let (bytes, change) = (::hex::decode(field()).unwrap(), field());
        if reactor != "consensus" {
            continue;
        }
        let ours = Message::decode(bytes.into()).is_ok();
        assert_eq!(ours, outcome == "accept", "{change}");
        *(if ours { &mut accepted } else { &mut refused }) += 1;
    }
    assert!(accepted > 300 && refused > 300, "{accepted}, {refused}");
}
