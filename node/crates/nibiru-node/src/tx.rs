//! Runs one transaction: `runTx` and `runMsgs` in the Go node's `baseapp.go`.

use std::panic::{catch_unwind, AssertUnwindSafe};

use nibiru_node_ante::{check_cosmos_tx, Admitted, AnteCtx, Mode};
use nibiru_node_fees::{bech32_address, sdk, NativeBank, TxGas};
use nibiru_node_store::{apply, Overlay};
use nibiru_node_tx::{message_signers, DecodedTx};
use nibiru_node_types::{AnyMsg, Batch, Event, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::Ctx;
use nibiru_std::proto::cosmos::base::abci::v1beta1::TxMsgData;
use prost::Message;
use prost_types::Any;
use serde::Serialize;

use crate::block::Env;
use crate::modules::Modules;
use crate::{Error, Result};

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct TxResult {
    pub codespace: String,
    /// 0 is success.
    pub code: u32,
    pub log: String,
    /// Encoded `TxMsgData` with one response per message.
    pub data: Vec<u8>,
    pub events: Vec<Event>,
    pub gas_wanted: u64,
    pub gas_used: u64,
    /// Order in the mempool, higher first.
    pub priority: i64,
}

/// What a transaction has done so far, kept when it fails.
pub(crate) struct Progress {
    gas: TxGas,
    ante_events: Vec<Event>,
    priority: i64,
}

impl Progress {
    // Unlike Go, a transaction that fails before it has its own meter reports
    // no gas. Go reports what the block's hooks used.
    pub fn new() -> Self {
        Self {
            gas: TxGas::unbounded(0),
            ante_events: vec![],
            priority: 0,
        }
    }
}

#[derive(Default)]
struct Executed {
    data: Vec<u8>,
    log: String,
    events: Vec<Event>,
}

impl Modules {
    /// Checks a transaction and, in `Deliver` and `Simulate` mode, runs its
    /// messages. The writes that survive are in `store`: those of the checks
    /// when the checks pass, and those of the messages when all succeed.
    ///
    /// An error means that this node is at fault and must stop. Everything that
    /// is wrong with the transaction is in the result.
    pub(crate) fn run_tx(
        &self,
        env: &mut Env,
        store: &mut dyn KvWrite,
        mode: Mode,
        bytes: &[u8],
    ) -> nibiru_node_types::Result<TxResult> {
        let deliver = mode == Mode::Deliver;
        let mut progress = Progress::new();
        let mut result = if deliver && env.gas.used() >= env.gas.limit() {
            Err(sdk::out_of_gas("no block gas left to run tx").into())
        } else {
            // A panic must neither stop the chain nor leave writes behind. Go
            // recovers here too, and reports the same code.
            let run =
                || self.check_and_run(env, store, mode, bytes, &mut progress);
            let result =
                catch_unwind(AssertUnwindSafe(run)).unwrap_or_else(|panic| {
                    let what = panic
                        .downcast_ref::<String>()
                        .map(String::as_str)
                        .or_else(|| panic.downcast_ref::<&str>().copied());
                    Err(sdk::panicked(what.unwrap_or("unknown")).into())
                });
            result.and_then(|(executed, batch)| {
                if deliver {
                    self.use_block_gas(env, &progress.gas)?;
                    apply(batch, store)?;
                }
                Ok(executed)
            })
        };
        env.evm.finish(deliver && result.is_ok());
        // A failed transaction uses block gas as well.
        if deliver && result.is_err() && env.gas.used() < env.gas.limit() {
            if let Err(over) = self.use_block_gas(env, &progress.gas) {
                result = Err(over);
            }
        }

        let Progress {
            gas,
            ante_events,
            priority,
        } = progress;
        let (gas_wanted, gas_used) = (gas.limit(), gas.used());
        let failed = |codespace, code, log, events| TxResult {
            codespace,
            code,
            log,
            events,
            gas_wanted,
            gas_used,
            priority,
            ..Default::default()
        };
        Ok(match result {
            Ok(Executed { data, log, events }) => {
                // Checks report no events for an accepted transaction.
                let executes = deliver || mode == Mode::Simulate;
                let events = if executes {
                    ante_events.into_iter().chain(events).collect()
                } else {
                    events
                };
                TxResult {
                    data,
                    ..failed(String::new(), 0, log, events)
                }
            }
            Err(Error::Abci {
                codespace,
                code,
                log,
            }) => failed(codespace, code, log, ante_events),
            Err(Error::OutOfGas) => {
                let log = format!(
                    "out of gas; gasWanted: {gas_wanted}, gasUsed: {gas_used}: out of gas"
                );
                failed("sdk".into(), 11, log, ante_events)
            }
            Err(Error::Node(fault)) => {
                return Err(nibiru_node_types::Error::Store(fault))
            }
        })
    }

    fn use_block_gas(&self, env: &mut Env, gas: &TxGas) -> Result<()> {
        env.gas
            .consume(gas.used().min(gas.limit()))
            .map_err(|_| Error::OutOfGas)
    }

    fn check_and_run(
        &self,
        env: &mut Env,
        store: &mut dyn KvWrite,
        mode: Mode,
        bytes: &[u8],
        progress: &mut Progress,
    ) -> Result<(Executed, Batch)> {
        let (tx, admitted) = self.admit(env, store, mode, bytes, progress)?;
        if !matches!(mode, Mode::Deliver | Mode::Simulate) {
            // Go answers with the log of zero messages.
            return Ok((
                Executed {
                    log: "[]".into(),
                    ..Default::default()
                },
                Batch::new(),
            ));
        }
        let mut branch = Overlay::new(&*store as &dyn KvRead);
        let executed = self.run_messages(
            env,
            &mut branch,
            &mut progress.gas,
            mode,
            &tx,
            &admitted,
            bytes,
        )?;
        Ok((executed, branch.into_batch()))
    }

    /// Decodes a transaction and runs the checks before its messages. Their
    /// writes go to `store` if all pass.
    pub(crate) fn admit(
        &self,
        env: &Env,
        store: &mut dyn KvWrite,
        mode: Mode,
        bytes: &[u8],
        progress: &mut Progress,
    ) -> Result<(DecodedTx, Admitted)> {
        let tx = nibiru_node_tx::decode(bytes)?;
        if tx.messages.is_empty() {
            return Err(sdk::invalid_request(
                "must contain at least one message",
            )
            .into());
        }
        tx.messages.iter().try_for_each(|m| match &*m.type_url {
            crate::evm::MSG_ETHEREUM_TX => crate::evm::validate(&tx, m),
            _ => self.validate(m),
        })?;

        let mut branch = Overlay::new(&*store as &dyn KvRead);
        let ante = AnteCtx {
            block: &env.ctx,
            mode,
            tx_bytes: bytes,
            block_max_gas: env.max_gas,
            last_committed_height: env.last_committed,
            min_gas_prices: &self.min_gas_prices,
        };
        let outcome = if tx.is_eth() {
            let index = env.evm.progress.tx_index;
            self.check_ethereum(&ante, &mut branch, &tx, index)
        } else {
            check_cosmos_tx(&ante, &NativeBank, &mut branch, &tx)
        };
        let batch = branch.into_batch();
        progress.gas = outcome.gas;
        let admitted = outcome.result?;
        progress.priority = admitted.priority;
        progress.ante_events = admitted.events.clone();
        apply(batch, store)?;
        Ok((tx, admitted))
    }

    #[allow(clippy::too_many_arguments)]
    fn run_messages(
        &self,
        env: &mut Env,
        store: &mut dyn KvWrite,
        gas: &mut TxGas,
        mode: Mode,
        tx: &DecodedTx,
        admitted: &Admitted,
        bytes: &[u8],
    ) -> Result<Executed> {
        // Such a transaction has one message.
        let mut ethereum = match tx.is_eth() {
            true => {
                Some(self.run_ethereum(env, store, gas, tx, admitted, bytes)?)
            }
            false => None,
        };
        let mut ctx = Ctx::new(&env.ctx);
        ctx.block_gas = env.gas.used();
        ctx.tx_index = (mode == Mode::Deliver).then_some(admitted.tx_counter);

        let (mut msg_responses, mut message_logs) = (vec![], vec![]);
        for (i, msg) in tx.messages.iter().enumerate() {
            let signer = message_signers(msg)?
                .into_iter()
                .next()
                .ok_or_else(|| sdk::panicked("message without a signer"))?;
            let result = match ethereum.take() {
                Some(result) => result,
                None => self.execute(&ctx, store, gas, &signer, msg).map_err(
                    |e| {
                        e.context(format!(
                            "failed to execute message; message index: {i}"
                        ))
                    },
                )?,
            };
            let events = message_events(msg, &signer, result.events);
            message_logs.push(events);
            msg_responses.push(Any {
                type_url: format!("{}Response", msg.type_url),
                value: result.data.into(),
            });
        }
        let data = TxMsgData {
            msg_responses,
            ..Default::default()
        }
        .encode_to_vec();
        Ok(Executed {
            data,
            log: log_text(&message_logs),
            events: message_logs.into_iter().flatten().collect(),
        })
    }
}

/// Puts the event that names the message in front of the message's own.
fn message_events(
    msg: &AnyMsg,
    signer: &[u8],
    events: Vec<Event>,
) -> Vec<Event> {
    let mut attributes = vec![
        ("action".to_string(), msg.type_url.clone()),
        ("sender".to_string(), bech32_address(signer)),
    ];
    let names_module = events
        .iter()
        .flat_map(|e| &e.attributes)
        .any(|(key, _)| key == "module");
    // "/cosmos.bank.v1beta1.MsgSend" belongs to "bank".
    if let (false, Some(module)) = (names_module, msg.type_url.split('.').nth(1))
    {
        attributes.push(("module".into(), module.into()));
    }
    let first = Event {
        kind: "message".into(),
        attributes,
    };
    std::iter::once(first).chain(events).collect()
}

/// The fields in the order that Go writes them, because clients read this.
#[derive(Serialize)]
struct MessageLog<'a> {
    msg_index: usize,
    events: Vec<EventLog<'a>>,
}

#[derive(Serialize)]
struct EventLog<'a> {
    #[serde(skip_serializing_if = "str::is_empty")]
    r#type: &'a str,
    attributes: Option<Vec<AttributeLog<'a>>>,
}

#[derive(Serialize)]
struct AttributeLog<'a> {
    #[serde(skip_serializing_if = "str::is_empty")]
    key: &'a str,
    #[serde(skip_serializing_if = "str::is_empty")]
    value: &'a str,
}

/// The `log` of a successful transaction, from the events of each message.
fn log_text(messages: &[Vec<Event>]) -> String {
    let logs: Vec<_> = messages
        .iter()
        .enumerate()
        .map(|(msg_index, events)| MessageLog {
            msg_index,
            events: events.iter().map(event_log).collect(),
        })
        .collect();
    go_json(&logs)
}

/// Encodes as Go's `json.Marshal`, which escapes characters that only occur
/// inside strings here.
pub(crate) fn go_json(value: &impl Serialize) -> String {
    serde_json::to_string(value)
        .expect("strings and numbers always encode")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('&', "\\u0026")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029")
}

fn event_log(event: &Event) -> EventLog<'_> {
    let attributes = event
        .attributes
        .iter()
        .map(|(key, value)| AttributeLog { key, value })
        .collect();
    EventLog {
        r#type: &event.kind,
        // Go writes null for an empty list.
        attributes: Some(attributes).filter(|a: &Vec<_>| !a.is_empty()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_log_is_written_like_go() {
        let event = |kind: &str, attributes: &[(&str, &str)]| Event {
            kind: kind.into(),
            attributes: attributes
                .iter()
                .map(|(k, v)| (k.to_string(), v.to_string()))
                .collect(),
        };
        let events = vec![
            event("transfer", &[("amount", "7unibi"), ("memo", "")]),
            event("wasm", &[("q", "a<b>&\"c\"")]),
            event("bare", &[]),
        ];
        assert_eq!(
            log_text(&[events]),
            concat!(
                r#"[{"msg_index":0,"events":["#,
                r#"{"type":"transfer","attributes":[{"key":"amount","value":"7unibi"},{"key":"memo"}]},"#,
                r#"{"type":"wasm","attributes":[{"key":"q","value":"a\u003cb\u003e\u0026\"c\""}]},"#,
                r#"{"type":"bare","attributes":null}]}]"#,
            )
        );
    }
}
