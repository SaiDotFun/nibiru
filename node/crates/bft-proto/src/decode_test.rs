//! Compares [`decode`] with the Go code on the messages in
//! `testdata/decode.txt`, which `testdata/gen.go` wrote. For a longer run,
//! write a larger file and point `BFT_PROTO_VECTORS` at it.

use super::*;
use crate::*;

fn recode<M: Message + Name + Default>(data: &[u8]) -> Result<Vec<u8>> {
    decode::<M>(data).map(|m| m.encode_to_vec())
}

fn recode_by_name(name: &str, data: &[u8]) -> Result<Vec<u8>> {
    match name.strip_prefix("tendermint.").unwrap_or(name) {
        "google.protobuf.BytesValue" => recode::<BytesValue>(data),
        "blocksync.Message" => recode::<blocksync::Message>(data),
        "consensus.Message" => recode::<consensus::Message>(data),
        "consensus.TimedWALMessage" => {
            recode::<consensus::TimedWalMessage>(data)
        }
        "mempool.Message" => recode::<mempool::Message>(data),
        "p2p.AuthSigMessage" => recode::<p2p::AuthSigMessage>(data),
        "p2p.DefaultNodeInfo" => recode::<p2p::DefaultNodeInfo>(data),
        "p2p.Message" => recode::<p2p::Message>(data),
        "p2p.Packet" => recode::<p2p::Packet>(data),
        "privval.Message" => recode::<privval::Message>(data),
        "state.State" => recode::<state::State>(data),
        "statesync.Message" => recode::<statesync::Message>(data),
        "types.Block" => recode::<types::Block>(data),
        "types.Evidence" => recode::<types::Evidence>(data),
        "types.ExtendedCommit" => recode::<types::ExtendedCommit>(data),
        "types.LightBlock" => recode::<types::LightBlock>(data),
        "types.Part" => recode::<types::Part>(data),
        "types.Proposal" => recode::<types::Proposal>(data),
        "types.Vote" => recode::<types::Vote>(data),
        _ => panic!("add {name} here"),
    }
}

/// Removes empty messages and unset times, so that the encodings of equal
/// values are equal.
fn without_defaults(mut data: &[u8], fields: Fields) -> Vec<u8> {
    let unset_time = Timestamp {
        seconds: -62_135_596_800,
        nanos: 0,
    };
    let mut out = Vec::new();
    while !data.is_empty() {
        let key = varint(&mut data).unwrap();
        let number = (key >> 3) as i32;
        let field = fields.iter().find(|f| f.number == number).unwrap();
        if key & 7 == 0 {
            put_varint(&mut out, key);
            put_varint(&mut out, varint(&mut data).unwrap());
            continue;
        }
        let len = varint(&mut data).unwrap();
        let mut value = take(&mut data, len).unwrap().to_vec();
        let unset = match field.kind {
            Kind::Message(fields) => {
                value = without_defaults(&value, fields);
                value.is_empty() && !matches!(field.repeat, Repeat::Last(_))
            }
            Kind::Time => value == unset_time.encode_to_vec(),
            Kind::Duration => value.is_empty(),
            _ => false,
        };
        if !unset {
            put_bytes(&mut out, number, &value);
        }
    }
    out
}

fn unhex(text: &str) -> Vec<u8> {
    (0..text.len())
        .step_by(2)
        .map(|i| u8::from_str_radix(&text[i..i + 2], 16).unwrap())
        .collect()
}

#[test]
fn reads_what_go_reads() {
    let path = std::env::var("BFT_PROTO_VECTORS").unwrap_or_else(|_| {
        concat!(env!("CARGO_MANIFEST_DIR"), "/testdata/decode.txt").into()
    });
    let (mut good, mut bad, mut wrong) = (0, 0, Vec::new());
    for line in std::fs::read_to_string(path).unwrap().lines() {
        // Name, message in hex, and Go's encoding of it or "error".
        let [name, data, go] =
            line.split(' ').collect::<Vec<_>>().try_into().unwrap();
        let fields = fields(name).unwrap();
        // Compares the values, not how they were written.
        let normal = |data: &[u8]| {
            without_defaults(&canonical(&[data], fields).unwrap(), fields)
        };
        let ours = recode_by_name(name, &unhex(data)).map(|d| normal(&d));
        let same = if go == "error" {
            bad += 1;
            ours.is_err()
        } else {
            good += 1;
            ours.as_ref().is_ok_and(|ours| *ours == normal(&unhex(go)))
        };
        if !same {
            wrong.push(format!("{line}\n  ours: {ours:02x?}"));
        }
    }
    assert!(good > 100 && bad > 100, "{good} good, {bad} bad");
    let shown = wrong
        .iter()
        .take(10)
        .cloned()
        .collect::<Vec<_>>()
        .join("\n");
    assert!(wrong.is_empty(), "{} differ:\n{shown}", wrong.len());
}
