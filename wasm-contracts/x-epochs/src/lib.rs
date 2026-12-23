#[cfg(not(feature = "library"))]
use nibiru_std::cw::entry_point;
use nibiru_std::cw::{
    to_json_binary, Binary, Deps, DepsMut, Env, Int128, Int64, MessageInfo,
    Order, Response, StdError, StdResult, Storage, Uint64,
};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};
use nibiru_std::cw_state::Map;

const EPOCHS: Map<&str, EpochInfo> = Map::new("epochs");

/// Raw storage key the host reads before each block. The value is the
/// earliest block time, as 8-byte big-endian signed Unix nanoseconds, at
/// which `begin_block` changes state. The host calls `sudo` only when the
/// block time has reached it, or when the key is missing. Only `begin_block`
/// writes it, because the host may import schedules after instantiation.
/// Deadlines outside the `i64` range saturate, and a contract with no
/// schedules stores `i64::MAX`. A new encoding gets a new key name.
pub const NEXT_DUE_KEY: &[u8] = b"next_due_v1";

/// The host imports initialized Go records, including their start times and
/// heights, either here or as raw `epochs` Map records after instantiation.
#[cw_serde]
pub struct InstantiateMsg {
    #[serde(default)]
    pub epochs: Vec<EpochInfo>,
}

#[cw_serde]
pub struct EpochInfo {
    pub identifier: String,
    /// Signed Unix nanoseconds preserve pre-1970 protobuf timestamps.
    pub start_time_ns: Int128,
    pub duration_ns: Int64,
    pub current_epoch: Uint64,
    pub current_epoch_start_time_ns: Int128,
    pub epoch_counting_started: bool,
    pub current_epoch_start_height: Int64,
}

#[cw_serde]
pub enum SudoMsg {
    BeginBlock {},
}

#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(EpochInfosResponse)]
    EpochInfos {},
    #[returns(CurrentEpochResponse)]
    CurrentEpoch { identifier: String },
}

#[cw_serde]
pub struct EpochInfosResponse {
    pub epochs: Vec<EpochInfo>,
}

#[cw_serde]
pub struct CurrentEpochResponse {
    pub current_epoch: Uint64,
}

/// The host receives these in Go keeper order, after all schedule writes.
/// For each transition it can emit the legacy end event, run the end hook,
/// emit the start event using the block timestamp, and run the start hook.
/// The only current consumer, inflation, takes the ended epoch as an argument
/// and does not query epoch storage during the hook.
#[cw_serde]
pub struct EpochTransition {
    pub identifier: String,
    pub ended_epoch: Option<Uint64>,
    pub started_epoch: Uint64,
}

#[cw_serde]
pub struct BeginBlockResponse {
    pub transitions: Vec<EpochTransition>,
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn instantiate(
    deps: DepsMut,
    _env: Env,
    _info: MessageInfo,
    msg: InstantiateMsg,
) -> StdResult<Response> {
    for epoch in msg.epochs {
        let identifier = epoch.identifier.as_str();
        if identifier.is_empty() || identifier.contains('\0') {
            return Err(StdError::generic_err("invalid epoch identifier"));
        }
        if epoch.duration_ns.is_zero()
            || epoch.current_epoch_start_height.i64() < 0
        {
            return Err(StdError::generic_err(
                "invalid epoch duration or start height",
            ));
        }
        if EPOCHS.has(deps.storage, identifier) {
            return Err(StdError::generic_err(format!(
                "duplicate epoch {identifier}"
            )));
        }
        EPOCHS.save(deps.storage, identifier, &epoch)?;
    }
    nibiru_std::cw2::set_contract_version(
        deps.storage,
        "x-epochs",
        env!("CARGO_PKG_VERSION"),
    )?;
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn sudo(deps: DepsMut, env: Env, msg: SudoMsg) -> StdResult<Response> {
    match msg {
        SudoMsg::BeginBlock {} => begin_block(deps.storage, env),
    }
}

fn begin_block(storage: &mut dyn Storage, env: Env) -> StdResult<Response> {
    let block_time = Int128::new(i128::from(env.block.time.nanos()));
    let block_height = Int64::new(
        i64::try_from(env.block.height)
            .map_err(|err| StdError::generic_err(err.to_string()))?,
    );
    let mut transitions = Vec::new();
    let mut epochs = all_epochs(storage)?;

    for epoch in epochs.iter_mut() {
        if block_time < due_at(epoch)? {
            continue;
        }

        let ended_epoch =
            epoch.epoch_counting_started.then_some(epoch.current_epoch);
        epoch.current_epoch = match ended_epoch {
            Some(ended) => ended.wrapping_add(Uint64::one()),
            None => Uint64::one(),
        };
        epoch.current_epoch_start_height = block_height;
        epoch.current_epoch_start_time_ns = block_time;
        epoch.epoch_counting_started = true;
        EPOCHS.save(storage, &epoch.identifier, epoch)?;

        transitions.push(EpochTransition {
            identifier: epoch.identifier.clone(),
            ended_epoch,
            started_epoch: epoch.current_epoch,
        });
    }
    save_next_due(storage, &epochs)?;

    Ok(Response::new()
        .set_data(to_json_binary(&BeginBlockResponse { transitions })?))
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn query(deps: Deps, _env: Env, msg: QueryMsg) -> StdResult<Binary> {
    match msg {
        QueryMsg::EpochInfos {} => to_json_binary(&EpochInfosResponse {
            epochs: all_epochs(deps.storage)?,
        }),
        QueryMsg::CurrentEpoch { identifier } => {
            let epoch = EPOCHS.may_load(deps.storage, &identifier)?.ok_or_else(
                || {
                    StdError::generic_err(format!(
                        "epoch with identifier {identifier} not found"
                    ))
                },
            )?;
            to_json_binary(&CurrentEpochResponse {
                current_epoch: epoch.current_epoch,
            })
        }
    }
}

/// The first block time at which `begin_block` advances this schedule.
fn due_at(epoch: &EpochInfo) -> StdResult<Int128> {
    if !epoch.epoch_counting_started {
        return Ok(epoch.start_time_ns);
    }
    let deadline = epoch
        .current_epoch_start_time_ns
        .checked_add(Int128::new(i128::from(epoch.duration_ns.i64())))?;
    Ok(deadline.max(epoch.start_time_ns))
}

fn save_next_due(storage: &mut dyn Storage, epochs: &[EpochInfo]) -> StdResult<()> {
    let mut next = i128::from(i64::MAX);
    for epoch in epochs {
        next = next.min(due_at(epoch)?.i128());
    }
    let next = next.clamp(i128::from(i64::MIN), i128::from(i64::MAX)) as i64;
    storage.set(NEXT_DUE_KEY, &next.to_be_bytes());
    Ok(())
}

fn all_epochs(storage: &dyn Storage) -> StdResult<Vec<EpochInfo>> {
    EPOCHS
        .range(storage, None, None, Order::Ascending)
        .map(|entry| entry.map(|(_, epoch)| epoch))
        .collect()
}

#[cfg(test)]
mod tests;
