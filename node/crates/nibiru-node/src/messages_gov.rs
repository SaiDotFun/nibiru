//! The native operations that x-gov asks for while it runs a message.

use nibiru_node_fees::{
    check_recipient, module_address, parse_bech32_address, Accounts, Bank, Coin,
    GasKv, NativeBank, U256,
};
use nibiru_node_tx::message_signers;
use nibiru_node_types::{Event, GasMeter, KvWrite};
use nibiru_node_wasm_host::{
    self as wasm, encode_address, sdk, wasm::UNKNOWN_MSG, Code,
};
use serde::Deserialize;
use serde_json::value::RawValue;

use crate::gov::proposal_messages;
use crate::messages::{
    read_module_account, validate_proposed, INVALID_CONTENT,
    INVALID_PROPOSAL_MSG,
};

pub(crate) const INVALID_SIGNER: Code = Code {
    codespace: "gov",
    code: 13,
    text: "expected gov account as only signer for proposal message",
};

/// `HostMsg` in the contract's `src/msg.rs`, without `execute_proposal`.
#[derive(Deserialize)]
#[serde(rename_all = "snake_case", deny_unknown_fields)]
enum HostMsg {
    CheckProposal {
        proposal_id: u64,
    },
    SendFromCaller {
        from: String,
        to: String,
        amount: Vec<HostCoin>,
    },
    SendFromModule {
        to: String,
        amount: Vec<HostCoin>,
    },
    BurnFromModule {
        amount: Vec<HostCoin>,
    },
    EmitEvent {
        kind: String,
        attributes: Vec<(String, String)>,
    },
}

#[derive(Deserialize)]
struct HostCoin {
    denom: String,
    amount: String,
}

fn coins(coins: Vec<HostCoin>) -> wasm::Result<Vec<Coin>> {
    let parse = |HostCoin { denom, amount }: HostCoin| {
        let amount = U256::from_str_radix(&amount, 10)
            .map_err(|_| sdk::INVALID_COINS.wrap(format!("{amount}{denom}")))?;
        Ok(Coin::new(denom, amount))
    };
    coins.into_iter().map(parse).collect()
}

/// Performs one operation while x-gov runs a message that `sender` signed.
pub(crate) fn apply_gov_operation(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    events: &mut Vec<Event>,
    sender: &[u8],
    msg: &RawValue,
) -> wasm::Result<()> {
    let msg: HostMsg = serde_json::from_str(msg.get())
        .map_err(|e| UNKNOWN_MSG.wrap(e.to_string()))?;
    let gov = module_address("gov");
    let kv = &mut GasKv::new(&mut *store, &mut *gas);
    match msg {
        HostMsg::CheckProposal { proposal_id } => {
            check_proposal(store, gas, &gov, proposal_id)?
        }
        HostMsg::SendFromCaller { from, to, amount } => {
            if from != encode_address(sender) || to != encode_address(&gov) {
                return Err(sdk::UNAUTHORIZED
                    .wrap("x-gov may only move its caller's deposit"));
            }
            read_module_account(kv, "gov")?;
            let amount = coins(amount)?;
            events.extend(NativeBank.send(kv, sender, &gov, &amount)?);
        }
        HostMsg::SendFromModule { to, amount } => {
            let address = parse_bech32_address(&to)?;
            check_recipient(&address, &to)?;
            let amount = coins(amount)?;
            events.extend(NativeBank.send(kv, &gov, &address, &amount)?);
        }
        HostMsg::BurnFromModule { amount } => {
            read_module_account(kv, "gov")?;
            events.extend(NativeBank.burn(kv, &gov, &coins(amount)?)?);
        }
        HostMsg::EmitEvent { kind, attributes } => {
            events.push(Event { kind, attributes })
        }
    }
    Ok(())
}

/// Go's `CheckProposalMsgs`: the gov account must be able to run each message
/// alone.
fn check_proposal(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    gov: &[u8],
    id: u64,
) -> wasm::Result<()> {
    for msg in proposal_messages(store, gas, id)? {
        validate_proposed(&msg)
            .map_err(|e| INVALID_PROPOSAL_MSG.wrap(e.to_string()))?;
        let signers =
            message_signers(&msg).map_err(nibiru_node_fees::Error::from)?;
        let [signer] = &signers[..] else {
            return Err(INVALID_SIGNER.error());
        };
        Accounts::get(&GasKv::new(store, gas), gov)?;
        if signer != gov {
            return Err(INVALID_SIGNER.wrap(encode_address(signer)));
        }
        if msg.type_url == "/cosmos.gov.v1.MsgExecLegacyContent" {
            // shortcut: Go tries the old content here, and accepts it if it
            // works. Add that when this node has handlers for old content.
            return Err(INVALID_CONTENT
                .wrap("this node has no handlers for legacy content"));
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use nibiru_node_fees::TxGas;
    use nibiru_node_types::MemStore;
    use nibiru_node_wasm_host::keys;
    use nibiru_std::proto::cosmos::gov::v1::MsgSubmitProposal;
    use prost::Message;
    use prost_types::Any;
    use serde_json::{json, Value};

    use super::*;
    use crate::gov::GOV;

    const ALICE: [u8; 20] = [1; 20];
    const CONTRACT: [u8; 32] = [9; 32];

    fn state() -> MemStore {
        let mut state = MemStore::default();
        for address in [&ALICE, &module_address("gov")] {
            Accounts::create(&mut state, address).unwrap();
            let coins = [Coin::new("unibi", U256::from(100))];
            NativeBank.mint(&mut state, address, &coins).unwrap();
        }
        state.set(&keys::x_contract(GOV), &CONTRACT).unwrap();
        state
    }

    fn run(
        state: &mut MemStore,
        sender: &[u8],
        msg: Value,
    ) -> wasm::Result<Vec<Event>> {
        let msg = RawValue::from_string(msg.to_string()).unwrap();
        let gas = &mut TxGas::unbounded(u64::MAX);
        let mut events = vec![];
        apply_gov_operation(state, gas, &mut events, sender, &msg)?;
        Ok(events)
    }

    fn deposit(from: &[u8], to: &[u8]) -> Value {
        json!({ "send_from_caller": {
            "from": encode_address(from), "to": encode_address(to),
            "amount": [{ "denom": "unibi", "amount": "30" }],
        } })
    }

    #[test]
    fn a_deposit_only_comes_from_the_signer() {
        let gov = module_address("gov");
        let state = &mut state();
        let own = deposit(&ALICE, &gov);
        assert!(run(state, &[2; 20], own.clone()).is_err());
        assert!(run(state, &ALICE, deposit(&ALICE, &[2; 20])).is_err());
        let balance = |state: &MemStore, address: &[u8]| {
            NativeBank.balance(state, address, "unibi").unwrap()
        };
        assert_eq!(balance(state, &ALICE), U256::from(100));
        run(state, &ALICE, own).unwrap();
        assert_eq!(balance(state, &ALICE), U256::from(70));
        assert_eq!(balance(state, &gov), U256::from(130));

        let coins = json!([{ "denom": "unibi", "amount": "130" }]);
        let burn = json!({ "burn_from_module": { "amount": coins } });
        run(state, &ALICE, burn).unwrap();
        assert_eq!(balance(state, &gov), U256::ZERO);
        let event = json!({ "emit_event": {
            "kind": "vote", "attributes": [["a", "b"]],
        } });
        let events = run(state, &ALICE, event).unwrap();
        assert_eq!(events[0].attributes, [("a".into(), "b".into())]);
    }

    #[test]
    fn a_proposal_may_only_need_the_gov_account() {
        // Two chunks of one encoding.
        let check = |from: &[u8]| {
            let mut msg = vec![];
            let sender = encode_address(from);
            prost::encoding::string::encode(1, &sender, &mut msg);
            prost::encoding::string::encode(
                2,
                &encode_address(&ALICE),
                &mut msg,
            );
            let coin = nibiru_std::proto::cosmos::base::v1beta1::Coin {
                denom: "unibi".into(),
                amount: "1".into(),
            };
            prost::encoding::message::encode(3, &coin, &mut msg);
            let stored = MsgSubmitProposal {
                messages: vec![Any {
                    type_url: nibiru_node_fees::MSG_SEND.into(),
                    value: msg.into(),
                }],
                ..Default::default()
            }
            .encode_to_vec();
            let mut state = state();
            for (i, chunk) in stored.chunks(50).enumerate() {
                let key = [
                    &keys::contract_store(&CONTRACT)[..],
                    b"\0\x08messages\0\x08",
                    &7u64.to_be_bytes(),
                    &(i as u32).to_be_bytes(),
                ];
                state.set(&key.concat(), chunk).unwrap();
            }
            let msg = json!({ "check_proposal": { "proposal_id": 7 } });
            run(&mut state, &ALICE, msg)
        };
        check(&module_address("gov")).unwrap();
        let error = check(&ALICE).unwrap_err().to_string();
        assert!(error.contains(INVALID_SIGNER.text), "{error}");
    }
}
