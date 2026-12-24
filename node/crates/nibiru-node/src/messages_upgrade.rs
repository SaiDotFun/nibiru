//! The messages by which governance schedules and cancels an upgrade. The
//! x-upgrade contract keeps the plan.

use nibiru_node_fees::{sdk::tx_decode, GasKv};
use nibiru_node_store::{store_key, Overlay};
use nibiru_node_types::{AnyMsg, Event, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{self as wasm, sdk, Ctx, State, WasmHost};
use nibiru_std::proto::cosmos::upgrade::v1beta1::{
    MsgCancelUpgrade, MsgSoftwareUpgrade, Plan,
};

use crate::messages::{action, decode, object, parse_address, Call};
use crate::messages_gov::INVALID_SIGNER;
use crate::messages_params::gov_address;
use crate::modules::upgrade_contract_key;
use crate::steps::{current_plan, UpgradePlan, SELECTION_FAILURE};
use crate::tx::go_json;

pub(crate) const UPGRADE: &str = "x/upgrade";

/// Go's zero time, which stands for no time.
const NO_TIME: i64 = -62_135_596_800;
/// The first second of the year 10000, which protobuf's time cannot reach.
const END_OF_TIME: i64 = 253_402_300_800;

pub(crate) fn parse(msg: &AnyMsg) -> wasm::Result<Option<Call>> {
    let (authority, json, refusal) = match msg.type_url.as_str() {
        "/cosmos.upgrade.v1beta1.MsgSoftwareUpgrade" => {
            let m: MsgSoftwareUpgrade = decode(msg)?;
            let plan = m.plan.unwrap_or_default();
            let time = target_time(&plan)?;
            check_authority(&m.authority)?;
            check_plan(&plan, time.is_some())
                .map_err(|e| sdk::INVALID_REQUEST.wrap(format!("plan: {e}")))?;
            let (nanos, refusal) = match time {
                None => ("null".into(), None),
                Some(time) => match u64::try_from(time) {
                    Ok(nanos) => (go_json(&nanos.to_string()), None),
                    Err(_) => (
                        String::new(),
                        Some("target time is outside Wasm timestamp range"),
                    ),
                },
            };
            let request = object(&[
                ("name", go_json(&plan.name)),
                ("block_height", go_json(&plan.height.to_string())),
                ("target_time_unix_nanos", nanos),
                ("info", go_json(&plan.info)),
            ]);
            (
                m.authority,
                action("schedule", &[("plan", request)]),
                refusal,
            )
        }
        "/cosmos.upgrade.v1beta1.MsgCancelUpgrade" => {
            let m: MsgCancelUpgrade = decode(msg)?;
            check_authority(&m.authority)?;
            (m.authority, action("cancel", &[]), None)
        }
        _ => return Ok(None),
    };
    let signer = check_authority(&authority)?;
    let call = Call::new(UPGRADE, signer, json);
    let gov = gov_address();
    Ok(Some(if authority != gov {
        let text = format!("expected {gov} got {authority}");
        call.refused(INVALID_SIGNER.wrap(text))
    } else if let Some(text) = refusal {
        call.refused(wasm::Error::undefined(text))
    } else {
        call
    }))
}

fn check_authority(text: &str) -> wasm::Result<Vec<u8>> {
    parse_address(text, "nibi")
        .map_err(|e| wasm::Error::undefined(format!("authority: {e}")))
}

/// The plan's time in nanoseconds since 1970, unless it is Go's zero time.
#[allow(deprecated)]
fn target_time(plan: &Plan) -> wasm::Result<Option<i128>> {
    let Some(time) = &plan.time else {
        return Ok(None);
    };
    if !(NO_TIME..END_OF_TIME).contains(&time.seconds)
        || !(0..1_000_000_000).contains(&time.nanos)
    {
        return Err(tx_decode("timestamp out of range").into());
    }
    let nanos =
        i128::from(time.seconds) * 1_000_000_000 + i128::from(time.nanos);
    let zero = i128::from(NO_TIME) * 1_000_000_000;
    Ok((nanos != zero).then_some(nanos))
}

/// Go's `ValidateScheduleRequest`. The contract checks the rest.
#[allow(deprecated)]
fn check_plan(plan: &Plan, timed: bool) -> Result<(), &'static str> {
    const NO_NAME: &str = "name cannot be empty";
    let ibc = match plan.upgraded_client_state {
        Some(_) => Err("upgrade logic for IBC has been moved to the IBC module"),
        None => Ok(()),
    };
    if timed {
        if plan.height != 0 {
            return Err("specify exactly one of upgrade height or time");
        }
        if plan.name.is_empty() {
            return Err(NO_NAME);
        }
        return ibc;
    }
    ibc?;
    if plan.name.is_empty() {
        return Err(NO_NAME);
    }
    if plan.height <= 0 {
        return Err("height must be greater than 0");
    }
    Ok(())
}

/// Sends the request to the contract, and removes what belonged to the plan
/// before it.
pub(crate) fn run(
    host: &WasmHost,
    ctx: &Ctx,
    branch: &mut Overlay<&dyn KvRead>,
    gas: &mut dyn GasMeter,
    contract: &[u8],
    call: &Call,
) -> wasm::Result<(Vec<u8>, Vec<Event>)> {
    // Go looks for the contract before each of its steps, for gas.
    for _ in 0..4 {
        GasKv::new(branch, gas).get(&upgrade_contract_key())?;
    }
    let old = current_plan(host, &*branch, ctx, contract)?;
    let mut events = vec![];
    let state = &mut State {
        store: branch,
        gas,
        events: &mut events,
    };
    let json = call.json().as_bytes();
    host.execute(ctx, state, contract, call.signer(), json, &[])?;
    let store = &mut GasKv::new(branch, gas);
    if let Some(UpgradePlan { height, .. }) = old {
        for name in ["upgradedClient", "upgradedConsState"] {
            let key = format!("upgradedIBCState/{height}/{name}");
            store.delete(&store_key("upgrade", key.as_bytes()))?;
        }
    }
    store.delete(&store_key("upgrade", SELECTION_FAILURE))?;
    Ok((vec![], events))
}
