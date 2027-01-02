#[cfg(not(feature = "library"))]
use nibiru_std::cw::entry_point;
use nibiru_std::cw::{
    to_json_binary, Binary, Deps, DepsMut, Env, Int128, Int64, MessageInfo,
    Order, Response, StdError, StdResult, Storage, Uint64,
};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};
use nibiru_std::cw_state::Map;

const EPOCHS: Map<&str, EpochInfo> = Map::new("epochs");

/// The host imports initialized Go records, including their start times and heights.
#[cw_serde]
pub struct InstantiateMsg {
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

    for mut epoch in all_epochs(storage)? {
        if block_time < epoch.start_time_ns {
            continue;
        }
        if epoch.epoch_counting_started {
            let deadline = epoch
                .current_epoch_start_time_ns
                .checked_add(Int128::new(i128::from(epoch.duration_ns.i64())))?;
            if block_time < deadline {
                continue;
            }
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
        EPOCHS.save(storage, &epoch.identifier, &epoch)?;

        transitions.push(EpochTransition {
            identifier: epoch.identifier,
            ended_epoch,
            started_epoch: epoch.current_epoch,
        });
    }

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

fn all_epochs(storage: &dyn Storage) -> StdResult<Vec<EpochInfo>> {
    EPOCHS
        .range(storage, None, None, Order::Ascending)
        .map(|entry| entry.map(|(_, epoch)| epoch))
        .collect()
}

#[cfg(test)]
mod tests;
