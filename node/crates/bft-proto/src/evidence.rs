use prost::bytes::{Buf, BufMut};
use prost::encoding::{skip_field, DecodeContext, WireType};
use prost::{DecodeError, Message};

use crate::types::{DuplicateVoteEvidence, LightClientAttackEvidence};

/// `tendermint.types.Evidence`, of which the last value counts.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Evidence {
    pub sum: Option<Sum>,
}

#[derive(Clone, PartialEq, prost::Oneof)]
pub enum Sum {
    #[prost(message, tag = "1")]
    DuplicateVoteEvidence(DuplicateVoteEvidence),
    #[prost(message, tag = "2")]
    LightClientAttackEvidence(LightClientAttackEvidence),
}

impl Message for Evidence {
    fn encode_raw<B: BufMut>(&self, buf: &mut B) {
        if let Some(sum) = &self.sum {
            sum.encode(buf);
        }
    }

    fn merge_field<B: Buf>(
        &mut self,
        tag: u32,
        wire_type: WireType,
        buf: &mut B,
        ctx: DecodeContext,
    ) -> Result<(), DecodeError> {
        if !matches!(tag, 1 | 2) {
            return skip_field(wire_type, tag, buf, ctx);
        }
        self.sum = None;
        Sum::merge(&mut self.sum, tag, wire_type, buf, ctx)
    }

    fn encoded_len(&self) -> usize {
        self.sum.as_ref().map_or(0, Sum::encoded_len)
    }

    fn clear(&mut self) {
        self.sum = None;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_repeated_field_replaces_the_first() {
        let encode = |total_voting_power, validator_power| {
            let ev = DuplicateVoteEvidence {
                total_voting_power,
                validator_power,
                ..Default::default()
            };
            Evidence {
                sum: Some(Sum::DuplicateVoteEvidence(ev)),
            }
            .encode_to_vec()
        };
        let last = encode(0, 2);
        let both = Evidence::decode(&[encode(1, 0), last.clone()].concat()[..])
            .unwrap();
        assert_eq!(both.encode_to_vec(), last);
    }
}
