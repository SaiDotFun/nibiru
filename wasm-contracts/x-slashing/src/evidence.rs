//! Punishes double signing once per validator and records the evidence.

use nibiru_std::cw::{DepsMut, Env, Int128, Response};
use nibiru_std::xcontract::HostQuery;
use prost::Message;
use sha2::{Digest, Sha256};

use crate::contract::{bech32_address, cons_address};
use crate::error::ContractError;
use crate::liveness::{load_info, slash};
use crate::msg::{Equivocation, EvidenceMaxAge};
use crate::staking;
use crate::state::{Pending, Slashed, Work, EVIDENCE, INFO, PARAMS};

/// December 31, 9999, 23:59:59 UTC. A tombstoned validator never returns.
const DOUBLE_SIGN_JAIL_END_NS: i128 = 253_402_300_799 * 1_000_000_000;
const VALIDATOR_UPDATE_DELAY: i64 = 1;

/// `cosmos.evidence.v1beta1.Equivocation`, which nibiru-std does not export.
#[derive(Clone, PartialEq, Message)]
struct ProtoEquivocation {
    #[prost(int64, tag = "1")]
    height: i64,
    #[prost(message, optional, tag = "2")]
    time: Option<prost_types::Timestamp>,
    #[prost(int64, tag = "3")]
    power: i64,
    #[prost(string, tag = "4")]
    consensus_address: String,
}

pub fn handle(
    deps: DepsMut<HostQuery>,
    env: Env,
    mut work: Work,
    response: Response,
) -> Result<Response, ContractError> {
    if work.evidence.is_empty() {
        return Ok(response);
    }
    let params = PARAMS.load(deps.storage)?;
    let staking = staking::address(deps.as_ref())?;
    while !work.evidence.is_empty() {
        let item = work.evidence.remove(0);
        let address = cons_address(&item.consensus_address)?;
        let status = staking::statuses(
            deps.as_ref(),
            &staking,
            vec![item.consensus_address.clone()],
        )?
        .remove(0);
        if !status.found
            || status.unbonded
            || too_old(&env, &item, work.evidence_max_age.as_ref())
        {
            continue;
        }
        let mut info = load_info(deps.storage, &address)?;
        if info.tombstoned {
            continue;
        }
        info.tombstoned = true;
        info.jailed_until_ns = Int128::new(DOUBLE_SIGN_JAIL_END_NS);
        INFO.save(deps.storage, &address, &info)?;
        EVIDENCE.save(deps.storage, &hash(&item)?, &item)?;

        let infraction_height = item.height.i64() - VALIDATOR_UPDATE_DELAY;
        let slashed = Slashed {
            address: item.consensus_address,
            power: item.power,
            double_sign: true,
            jail: !status.jailed,
        };
        return slash(
            deps,
            staking,
            Pending {
                slashed,
                rest: work,
            },
            infraction_height,
            &params,
            response,
        );
    }
    Ok(response)
}

/// Evidence is stale only when it is past both limits.
fn too_old(
    env: &Env,
    item: &Equivocation,
    limit: Option<&EvidenceMaxAge>,
) -> bool {
    limit.is_some_and(|limit| {
        let blocks = env.block.height as i64 - item.height.i64();
        let age = i128::from(env.block.time.nanos()) - item.time_ns.i128();
        age > i128::from(limit.duration_ns.i64()) && blocks > limit.blocks.i64()
    })
}

/// SHA-256 of the protobuf record, the identifier x/evidence uses.
pub fn hash(item: &Equivocation) -> Result<[u8; 32], ContractError> {
    let time = item.time_ns.i128();
    let record = ProtoEquivocation {
        height: item.height.i64(),
        time: Some(prost_types::Timestamp {
            seconds: time.div_euclid(1_000_000_000) as i64,
            nanos: time.rem_euclid(1_000_000_000) as i32,
        }),
        power: item.power.i64(),
        consensus_address: bech32_address(&cons_address(
            &item.consensus_address,
        )?),
    };
    Ok(Sha256::digest(record.encode_to_vec()).into())
}
