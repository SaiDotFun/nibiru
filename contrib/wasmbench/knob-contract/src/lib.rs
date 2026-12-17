use cosmwasm_std::{
    entry_point, from_json, to_json_binary, DepsMut, Env, MessageInfo, Order,
    Response, StdError, StdResult,
};
use cw_storage_plus::Map;
use serde::{Deserialize, Serialize};
use std::hint::black_box;

const SEED: Map<u32, Vec<u8>> = Map::new("seed");
const WRITE: Map<u32, Vec<u8>> = Map::new("write");

#[derive(Deserialize)]
pub struct Seed {
    keys: u32,
    value_bytes: usize,
}

#[derive(Default, Deserialize)]
#[serde(default)]
pub struct Knobs {
    reads: u32,
    writes: u32,
    removes: u32,
    has: u32,
    ranges: u32,
    steps: usize,
    value_bytes: usize,
    compute: u32,
    json_bytes: usize,
}

#[derive(Debug, Default, Deserialize, PartialEq, Serialize)]
struct Counts {
    reads: u32,
    read_bytes: usize,
    writes: u32,
    removes: u32,
    has: u32,
    ranges: u32,
    steps: usize,
    key_sum: u64,
    compute: u32,
    checksum: u32,
    json_bytes: usize,
}

#[entry_point]
pub fn instantiate(
    deps: DepsMut,
    _: Env,
    _: MessageInfo,
    msg: Seed,
) -> StdResult<Response> {
    let value = vec![b'v'; msg.value_bytes];
    for i in 0..msg.keys {
        deps.storage.set(&SEED.key(i), &value);
    }
    Ok(Response::new())
}

#[entry_point]
pub fn sudo(deps: DepsMut, _: Env, msg: Knobs) -> StdResult<Response> {
    run(deps, msg)
}

#[entry_point]
pub fn execute(
    deps: DepsMut,
    _: Env,
    _: MessageInfo,
    msg: Knobs,
) -> StdResult<Response> {
    run(deps, msg)
}

fn run(deps: DepsMut, msg: Knobs) -> StdResult<Response> {
    let storage = deps.storage;
    let mut counts = Counts::default();
    for i in 0..msg.reads {
        let value = storage
            .get(&SEED.key(i))
            .ok_or_else(|| StdError::generic_err("unseeded read"))?;
        counts.reads += 1;
        counts.read_bytes += value.len();
    }
    if msg.writes != 0 {
        let value = vec![b'w'; msg.value_bytes];
        for i in 0..msg.writes {
            storage.set(&WRITE.key(i), &value);
            counts.writes += 1;
        }
    }
    for i in 0..msg.has {
        if !SEED.key(i).has(storage) {
            return Err(StdError::generic_err("unseeded has"));
        }
        counts.has += 1;
    }
    // The seeded keys sort before the write keys in CosmWasm's length-prefixed maps.
    for _ in 0..msg.ranges {
        counts.ranges += 1;
        #[cfg(feature = "key-only")]
        let keys = storage.range_keys(None, None, Order::Ascending);
        #[cfg(not(feature = "key-only"))]
        let keys = storage.range(None, None, Order::Ascending).map(|(k, _)| k);
        for key in keys.take(msg.steps) {
            counts.steps += 1;
            counts.key_sum += u64::from(key[key.len() - 1]);
        }
    }
    for i in 0..msg.removes {
        storage.remove(&SEED.key(i));
        counts.removes += 1;
    }

    // A loop-carried xorshift prevents LLVM from replacing the loop with a formula.
    let mut checksum = black_box(1u32);
    for _ in 0..msg.compute {
        checksum ^= checksum << 13;
        checksum ^= checksum >> 17;
        checksum ^= checksum << 5;
    }
    counts.compute = msg.compute;
    counts.checksum = checksum;
    if msg.json_bytes != 0 {
        let encoded = to_json_binary(&"j".repeat(msg.json_bytes))?;
        let decoded: String = from_json(encoded)?;
        counts.json_bytes = decoded.len();
    }
    Ok(Response::new().set_data(to_json_binary(&counts)?))
}

#[cfg(test)]
mod tests {
    use super::*;
    use cosmwasm_std::testing::{mock_dependencies, mock_env, mock_info};
    use cosmwasm_std::Storage;

    #[test]
    fn both_entry_points_return_counts_and_apply_the_knobs() {
        for use_sudo in [false, true] {
            let mut deps = mock_dependencies();
            let env = mock_env();
            let info = mock_info("bench", &[]);
            instantiate(
                deps.as_mut(),
                env.clone(),
                info.clone(),
                Seed {
                    keys: 8,
                    value_bytes: 32,
                },
            )
            .unwrap();
            let msg = Knobs {
                reads: 2,
                writes: 1,
                removes: 1,
                has: 3,
                ranges: 2,
                steps: 5,
                value_bytes: 8,
                compute: 1,
                json_bytes: 256,
            };
            let result = if use_sudo {
                sudo(deps.as_mut(), env, msg)
            } else {
                execute(deps.as_mut(), env, info, msg)
            }
            .unwrap();
            assert_eq!(
                from_json::<Counts>(result.data.unwrap()).unwrap(),
                Counts {
                    reads: 2,
                    read_bytes: 64,
                    writes: 1,
                    removes: 1,
                    has: 3,
                    ranges: 2,
                    steps: 10,
                    key_sum: 20,
                    compute: 1,
                    checksum: 270369,
                    json_bytes: 256,
                }
            );
            assert!(!SEED.key(0).has(&deps.storage));
            assert_eq!(deps.storage.get(&WRITE.key(0)).unwrap(), vec![b'w'; 8]);
        }
    }

    #[test]
    fn unseeded_reads_and_has_fail() {
        for msg in [
            Knobs {
                reads: 1,
                ..Knobs::default()
            },
            Knobs {
                has: 1,
                ..Knobs::default()
            },
        ] {
            assert!(sudo(mock_dependencies().as_mut(), mock_env(), msg).is_err());
        }
    }
}
