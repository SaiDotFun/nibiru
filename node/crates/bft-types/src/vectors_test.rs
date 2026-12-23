//! Compares this crate with vectors that `testdata/gen.go` made with the Go
//! code. For a longer run, write a larger file and point `BFT_TYPES_VECTORS`
//! at it.

use nibiru_bft_proto::{
    abci, crypto, libs, state as pstate, types as pb, Message, Name,
};
use serde_json::Value;

use crate::merkle::Proof;
use crate::*;

fn vectors(section: &str) -> Vec<Value> {
    let path = std::env::var("BFT_TYPES_VECTORS").unwrap_or_else(|_| {
        concat!(env!("CARGO_MANIFEST_DIR"), "/testdata/vectors.json").into()
    });
    let file: Value =
        serde_json::from_slice(&std::fs::read(path).unwrap()).unwrap();
    let cases = file[section].as_array().unwrap().clone();
    assert!(!cases.is_empty());
    cases
}

fn bytes(v: &Value) -> Bytes {
    hex::decode(v.as_str().unwrap()).unwrap().into()
}

fn msg<M: Message + Default>(v: &Value) -> M {
    M::decode(bytes(v)).unwrap()
}

/// Decodes a field into one of our types.
fn read<M, T>(v: &Value) -> T
where
    M: Message + Default,
    T: TryFrom<M, Error = Error>,
{
    msg::<M>(v).try_into().unwrap()
}

fn list<T>(v: &Value, f: impl Fn(&Value) -> T) -> Vec<T> {
    v.as_array().unwrap().iter().map(f).collect()
}

fn text(v: &Value) -> &str {
    v.as_str().unwrap()
}

fn int(v: &Value) -> i64 {
    v.as_i64().unwrap()
}

#[test]
fn merkle_roots_and_proofs() {
    for case in vectors("merkle") {
        let items = list(&case["items"], bytes);
        let (root, proofs) = merkle::proofs(&items);
        assert_eq!(root[..], bytes(&case["root"]));
        assert_eq!(merkle::root(&items), root);
        let expected: Vec<Proof> =
            list(&case["proofs"], read::<crypto::Proof, _>);
        assert_eq!(proofs, expected);
        for (i, (proof, item)) in proofs.iter().zip(&items).enumerate() {
            proof.verify(&root, item).unwrap();
            assert!(proof.verify(&root, b"another item").is_err());
            if items.len() > 1 {
                let moved = Proof {
                    index: ((i + 1) % items.len()) as i64,
                    ..proof.clone()
                };
                assert!(moved.verify(&root, item).is_err());
                let longer = Proof {
                    aunts: [&proof.aunts[..], &proof.aunts[..1]].concat(),
                    ..proof.clone()
                };
                assert!(longer.verify(&root, item).is_err());
            }
        }
    }
}

#[test]
fn sign_bytes() {
    for case in vectors("votes") {
        let vote: Vote = read::<pb::Vote, _>(&case["pb"]);
        let chain_id = text(&case["chain_id"]);
        assert_eq!(vote.sign_bytes(chain_id), bytes(&case["sign_bytes"]));
        assert_eq!(
            vote.extension_sign_bytes(chain_id),
            bytes(&case["extension_sign_bytes"])
        );
    }
    for case in vectors("proposals") {
        let proposal: Proposal = read::<pb::Proposal, _>(&case["pb"]);
        assert_eq!(
            proposal.sign_bytes(text(&case["chain_id"])),
            bytes(&case["sign_bytes"])
        );
    }
}

/// Builds the block that Go's `State.MakeBlock` built, from the same inputs.
#[test]
fn blocks() {
    for case in vectors("blocks") {
        let state: State = read::<pstate::State, _>(&case["state"]);
        let (txs, evidence) = if case["big"].as_bool().unwrap() {
            let tx: Vec<u8> =
                (0..2 * BLOCK_PART_SIZE).map(|i| i as u8).collect();
            (vec![tx.into()], vec![])
        } else {
            let block = Block::decode(bytes(&case["pb"])).unwrap();
            (block.txs, block.evidence)
        };
        let last_commit = read::<pb::Commit, _>(&case["last_commit"]);
        let block = state
            .make_block(
                int(&case["height"]),
                txs,
                last_commit,
                evidence,
                bytes(&case["proposer"]),
            )
            .unwrap();
        block.validate().unwrap();
        assert_eq!(block.hash(), bytes(&case["hash"]));
        if let Some(pb) = case.get("pb") {
            assert_eq!(block.encode(), bytes(pb));
        }
        let parts = block.part_set();
        assert_eq!(
            pb::PartSetHeader::from(parts.header()),
            msg(&case["part_set_header"])
        );
        assert_eq!(
            pb::BlockMeta::from(&BlockMeta::new(&block, &parts)),
            msg(&case["meta"])
        );
        BlockMeta::try_from(msg::<pb::BlockMeta>(&case["meta"])).unwrap();

        let mut received = PartSet::from_header(parts.header().clone()).unwrap();
        for i in (0..parts.header().total).rev() {
            assert!(received.assemble().is_none());
            let part: Part = pb::Part::from(&**parts.part(i).unwrap())
                .try_into()
                .unwrap();
            let mut changed = part.clone();
            changed.bytes = [&part.bytes[1..], b"x"].concat().into();
            assert!(received.add(changed).is_err());
            assert!(received.add(part.clone()).unwrap());
            assert!(!received.add(part).unwrap());
        }
        assert_eq!(received, parts);
        assert_eq!(Block::decode(received.assemble().unwrap()).unwrap(), block);
    }
}

#[test]
fn evidence() {
    for case in vectors("evidence") {
        let ev: Evidence = read::<pb::Evidence, _>(&case["pb"]);
        assert_eq!(ev.hash(), bytes(&case["hash"]));
        assert_eq!(ev.to_abci(), list(&case["abci"], msg::<abci::Misbehavior>));
        let twice = [ev.clone(), ev];
        assert_eq!(evidence_hash(&twice), bytes(&case["list_hash"]));
        assert_eq!(evidence_size(&twice), int(&case["list_size"]));
    }
}

/// Repeats the rotations, updates and copies that Go made.
#[test]
fn validator_sets() {
    for case in vectors("validator_sets") {
        let read_all = |v: &Value| list(v, read::<pb::Validator, Validator>);
        let mut set = match case.get("pb") {
            Some(pb) => read::<pb::ValidatorSet, _>(pb),
            None => ValidatorSet::new(read_all(&case["validators"])).unwrap(),
        };
        for (i, step) in case["steps"].as_array().unwrap().iter().enumerate() {
            match text(&step["op"]) {
                "start" => {}
                "copy" => set = set.clone(),
                "increment" => {
                    set.increment_proposer_priority(int(&step["times"]) as u32)
                }
                "update" => {
                    let before = set.clone();
                    let result = set.update(read_all(&step["changes"]));
                    assert_eq!(
                        result.is_ok(),
                        step["ok"],
                        "step {i}: {result:?}"
                    );
                    assert!(result.is_ok() || set == before);
                }
                op => panic!("unknown step {op}"),
            }
            let after = &step["after"];
            assert_eq!(
                pb::ValidatorSet::from(&set),
                msg(&after["pb"]),
                "step {i}: {step}"
            );
            assert_eq!(set.hash(), bytes(&after["hash"]));
            assert_eq!(
                set.proposer_priority_hash(),
                bytes(&after["priority_hash"])
            );
        }
    }
}

/// The proposers of four rounds at each of many heights, while validators
/// join, leave and change their power.
#[test]
fn proposer_rotation() {
    for case in vectors("rotation") {
        let read_all = |v: &Value| list(v, read::<pb::Validator, Validator>);
        let mut set = ValidatorSet::new(read_all(&case["validators"])).unwrap();
        for (height, block) in
            case["blocks"].as_array().unwrap().iter().enumerate()
        {
            if let Some(changes) = block.get("changes") {
                let result = set.update(read_all(changes));
                assert_eq!(
                    result.is_ok(),
                    block["ok"],
                    "height {height}: {result:?}"
                );
            }
            set = set.clone();
            set.increment_proposer_priority(1);
            for (round, proposer) in
                block["proposers"].as_array().unwrap().iter().enumerate()
            {
                let mut at = set.clone();
                if round > 0 {
                    at.increment_proposer_priority(round as u32);
                }
                let ours = &at.proposer().unwrap().address;
                assert_eq!(
                    *ours,
                    bytes(proposer),
                    "height {height}, round {round}"
                );
            }
            assert_eq!(
                set.proposer_priority_hash(),
                bytes(&block["priority_hash"])
            );
            assert_eq!(set.hash(), bytes(&block["hash"]));
        }
    }
}

fn kind(result: &Result<()>) -> &'static str {
    match result {
        Ok(()) => "ok",
        Err(Error::NotEnoughVotingPower { .. }) => "power",
        Err(Error::Invalid(_)) => "invalid",
    }
}

/// Commits with one fault each fail here for the same reason as in Go.
#[test]
fn faulty_commits() {
    for case in vectors("failures") {
        let set: ValidatorSet = read::<pb::ValidatorSet, _>(&case["validators"]);
        let id = BlockId::try_from(Some(msg::<pb::BlockId>(&case["block_id"])))
            .unwrap();
        let extended: ExtendedCommit =
            read::<pb::ExtendedCommit, _>(&case["commit"]);
        let (chain, height) = (text(&case["chain_id"]), int(&case["height"]));
        let commit = extended.to_commit();
        let third = Fraction {
            numerator: 1,
            denominator: 3,
        };
        for (check, result) in [
            ("verify", set.verify_commit(chain, &id, height, &commit)),
            (
                "light",
                set.verify_commit_light(chain, &id, height, &commit, false),
            ),
            (
                "light_all",
                set.verify_commit_light(chain, &id, height, &commit, true),
            ),
            (
                "trusting",
                set.verify_commit_light_trusting(chain, &commit, third, false),
            ),
            (
                "trusting_all",
                set.verify_commit_light_trusting(chain, &commit, third, true),
            ),
            (
                "extended",
                set.verify_extended_commit(chain, &id, height, &extended),
            ),
        ] {
            let name = text(&case["name"]);
            assert_eq!(
                kind(&result),
                text(&case[check]),
                "{name}, {check}: {result:?}"
            );
        }
    }
}

#[test]
fn commit_verification_and_block_time() {
    let mut seen = std::collections::BTreeSet::new();
    for (i, case) in vectors("verify").iter().enumerate() {
        let set: ValidatorSet = read::<pb::ValidatorSet, _>(&case["validators"]);
        let trusted: ValidatorSet =
            read::<pb::ValidatorSet, _>(&case["trusted"]);
        let commit: Commit = read::<pb::Commit, _>(&case["commit"]);
        assert_eq!(commit.hash(), bytes(&case["commit_hash"]));
        let (chain, id) = (text(&case["chain_id"]), &commit.block_id);
        let trust = Fraction {
            numerator: int(&case["numerator"]),
            denominator: int(&case["denominator"]),
        };
        for (name, result) in [
            ("verify", set.verify_commit(chain, id, 7, &commit)),
            (
                "light",
                set.verify_commit_light(chain, id, 7, &commit, false),
            ),
            (
                "light_all",
                set.verify_commit_light(chain, id, 7, &commit, true),
            ),
            (
                "trusting",
                trusted
                    .verify_commit_light_trusting(chain, &commit, trust, false),
            ),
            (
                "trusting_all",
                trusted
                    .verify_commit_light_trusting(chain, &commit, trust, true),
            ),
            ("wrong_height", set.verify_commit(chain, id, 8, &commit)),
        ] {
            let kind = kind(&result);
            assert_eq!(kind, text(&case[name]), "case {i}, {name}: {result:?}");
            seen.insert((name, kind));
        }
        let median = median_time(&commit, &trusted);
        if case["unknown_signers"].as_bool().unwrap() {
            assert!(median.is_err());
            continue;
        }
        for (name, time) in [
            ("median", median),
            ("median_legacy", median_time_legacy(&commit, &trusted)),
        ] {
            // A failed rule gives zero.
            let time = time.unwrap_or_default();
            assert_eq!(
                [time.seconds(), i64::from(time.nanos())][..],
                list(&case[name], int)
            );
        }
    }
    for name in ["verify", "light", "light_all", "trusting", "trusting_all"] {
        for kind in ["ok", "power", "invalid"] {
            assert!(
                seen.contains(&(name, kind)),
                "no case where {name} gives {kind}"
            );
        }
    }
}

#[test]
fn consensus_params() {
    for case in vectors("params") {
        let params: ConsensusParams =
            read::<pb::ConsensusParams, _>(&case["pb"]);
        assert_eq!(params.hash(), bytes(&case["hash"]));
        assert_eq!(
            pb::ConsensusParams::from(&params).encode_to_vec(),
            bytes(&case["pb"])
        );
        let update = msg(&case["update"]);
        let ok = params
            .validate_update(&update, int(&case["height"]))
            .is_ok();
        assert_eq!(ok, case["update_ok"], "{params:?} {update:?}");
        let after = params.updated(&update).unwrap();
        assert_eq!(
            pb::ConsensusParams::from(&after).encode_to_vec(),
            bytes(&case["after"])
        );
        assert_eq!(after.validate().is_ok(), case["after_ok"], "{after:?}");
    }
}

#[test]
fn results_and_block_room() {
    for case in vectors("results") {
        let results = list(&case["results"], msg::<abci::ExecTxResult>);
        assert_eq!(results_hash(&results), bytes(&case["hash"]));
    }
    for case in vectors("room") {
        let validators = int(&case["validators"]) as usize;
        let room = max_data_bytes(
            int(&case["max_bytes"]),
            int(&case["evidence"]),
            validators,
        );
        assert_eq!(room, Ok(int(&case["room"])));
    }
    assert!(max_data_bytes(100, 0, 1).is_err());
}

#[test]
fn bit_arrays() {
    for case in vectors("bits") {
        let a: BitArray = read::<libs::bits::BitArray, _>(&case["a"]);
        let b: BitArray = read::<libs::bits::BitArray, _>(&case["b"]);
        let encoded: Option<libs::bits::BitArray> = (&a).into();
        assert_eq!(encoded, Some(msg(&case["a"])));
        for (name, bits) in [
            ("a_bits", a.clone()),
            ("or", a.or(&b)),
            ("and", a.and(&b)),
            ("sub", a.sub(&b)),
            ("not", a.not()),
        ] {
            let show = |i| if bits.get(i) { 'x' } else { '_' };
            let shown: String = (0..bits.size()).map(show).collect();
            assert_eq!(shown, text(&case[name]), "{name}: {a:?} {b:?}");
        }
        assert_eq!(a.is_empty(), case["empty"]);
        assert_eq!(a.is_full(), case["full"]);
    }
}

/// Decodes and encodes again, or `None` if we reject the bytes.
fn recode<M, T>(data: Bytes) -> Option<Vec<u8>>
where
    M: Message + Name + Default + for<'a> From<&'a T>,
    T: TryFrom<M, Error = Error>,
{
    let value: T = nibiru_bft_proto::decode::<M>(data).ok()?.try_into().ok()?;
    Some(M::from(&value).encode_to_vec())
}

/// Reads the same values as Go from valid and damaged messages.
#[test]
fn decoding() {
    let mut failures = Vec::new();
    for (i, case) in vectors("decode").iter().enumerate() {
        let data = bytes(&case["pb"]);
        let kind = text(&case["kind"]);
        let ours = match kind {
            "proof" => recode::<crypto::Proof, Proof>(data),
            "vote" => recode::<pb::Vote, Vote>(data),
            "proposal" => recode::<pb::Proposal, Proposal>(data),
            "part" => recode::<pb::Part, Part>(data),
            "commit" => recode::<pb::Commit, Commit>(data),
            "extended_commit" => {
                recode::<pb::ExtendedCommit, ExtendedCommit>(data)
            }
            "validator_set" => recode::<pb::ValidatorSet, ValidatorSet>(data),
            "evidence" => recode::<pb::Evidence, Evidence>(data),
            "block" => Block::decode(data).ok().map(|b| b.encode().to_vec()),
            "state" => recode::<pstate::State, State>(data),
            _ => panic!("unknown kind {kind}"),
        };
        let go = case["ok"]
            .as_bool()
            .unwrap()
            .then(|| bytes(case.get("encoded").unwrap_or(&case["pb"])).to_vec());
        if ours != go {
            let show = |v: &Option<Vec<u8>>| v.as_ref().map(hex::encode);
            failures.push(format!(
                "case {i}, {kind} {}\n  Go   {:?}\n  Rust {:?}",
                case["pb"],
                show(&go),
                show(&ours)
            ));
        }
    }
    assert!(
        failures.is_empty(),
        "{} differ:\n{}",
        failures.len(),
        failures.join("\n")
    );
}
