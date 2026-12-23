//! What subscribers get for each block, in the order of `fireEvents` in
//! `bft/state/execution.go`.

use std::sync::{Arc, Mutex, OnceLock, Weak};

use nibiru_bft_state::CommittedBlock;
use nibiru_bft_types::proto::{abci, crypto::public_key::Sum};
use nibiru_bft_types::*;
use serde::Serialize;
use serde_json::value::RawValue;
use tokio::sync::broadcast;

use crate::blocks::Blocks;
use crate::filter::LiveFilter;
use crate::json::{go, nullable, Go, LiveTxResult};
use crate::jsonrpc::encode;
use crate::methods::tx_hash;
use crate::query::{Events, Query};
use crate::ChainBackend;

/// Blocks that a subscriber may be behind before it is cut off.
const BLOCK_BUFFER: usize = 64;

pub struct Message {
    block: Arc<CommittedBlock>,
    kind: MessageKind,
    events: Events,
    /// The JSON of the data, made once for all subscribers.
    data: OnceLock<Box<RawValue>>,
}

enum MessageKind {
    NewBlock,
    NewBlockHeader,
    NewBlockHeaderSlim,
    NewBlockEvents,
    NewEvidence(usize),
    Tx(usize),
    ValidatorSetUpdates(Vec<Validator>),
}

impl MessageKind {
    fn name(&self) -> &'static str {
        match self {
            Self::NewBlock => "NewBlock",
            Self::NewBlockHeader => "NewBlockHeader",
            Self::NewBlockHeaderSlim => "NewBlockHeaderSlim",
            Self::NewBlockEvents => "NewBlockEvents",
            Self::NewEvidence(_) => "NewEvidence",
            Self::Tx(_) => "Tx",
            Self::ValidatorSetUpdates(_) => "ValidatorSetUpdates",
        }
    }
}

pub fn messages(block: &Arc<CommittedBlock>) -> Vec<Message> {
    use MessageKind::*;
    let message = |kind: MessageKind, events: &[abci::Event]| {
        let mut events = by_key(events);
        let name = kind.name().to_string();
        events.entry("tm.event".into()).or_default().push(name);
        if let Tx(i) = kind {
            let hash = hash_text(&block.block.txs[i]);
            let height = block.block.header.height.to_string();
            events.entry("tx.hash".into()).or_default().push(hash);
            events.entry("tx.height".into()).or_default().push(height);
        }
        Message {
            block: block.clone(),
            kind,
            events,
            data: OnceLock::new(),
        }
    };
    let results = &block.results;
    let mut all = vec![
        message(NewBlock, &results.events),
        message(NewBlockHeader, &[]),
        message(NewBlockHeaderSlim, &[]),
        message(NewBlockEvents, &results.events),
    ];
    for i in 0..block.block.evidence.len() {
        all.push(message(NewEvidence(i), &[]));
    }
    // The store has checked that both have the same length.
    let txs = block.block.txs.len().min(results.tx_results.len());
    for i in 0..txs {
        all.push(message(Tx(i), &results.tx_results[i].events));
    }
    // Nibiru has only Ed25519 validators.
    let updates: Vec<_> = results
        .validator_updates
        .iter()
        .filter_map(|update| match update.pub_key.as_ref()?.sum.as_ref()? {
            Sum::Ed25519(key) => {
                let key = PublicKey(key[..].try_into().ok()?);
                Some(Validator::new(key, update.power))
            }
            _ => None,
        })
        .collect();
    if !updates.is_empty() {
        all.push(message(ValidatorSetUpdates(updates), &[]));
    }
    all
}

fn hash_text(tx: &[u8]) -> String {
    hex::encode_upper(tx_hash(tx))
}

fn by_key(events: &[abci::Event]) -> Events {
    let mut found = Events::new();
    for event in events.iter().filter(|e| !e.r#type.is_empty()) {
        for a in event.attributes.iter().filter(|a| !a.key.is_empty()) {
            let key = format!("{}.{}", event.r#type, a.key);
            found.entry(key).or_default().push(a.value.clone());
        }
    }
    found
}

impl Message {
    fn data(&self) -> &RawValue {
        self.data.get_or_init(|| {
            let value = self.value();
            let json = format!(
                r#"{{"type":"tendermint/event/{}","value":{value}}}"#,
                self.kind.name()
            );
            RawValue::from_string(json).expect("the value is JSON")
        })
    }

    fn value(&self) -> String {
        let block = &self.block.block;
        let results = &self.block.results;
        let height = block.header.height;
        let time = block.header.time;
        match &self.kind {
            MessageKind::NewBlock => {
                #[derive(Serialize)]
                struct Data<'a> {
                    block: Go<Block>,
                    block_id: Go<&'a BlockId>,
                    result_finalize_block: Go<&'a abci::ResponseFinalizeBlock>,
                }
                encode(&Data {
                    block: Go((**block).clone()),
                    block_id: Go(&self.block.id),
                    result_finalize_block: Go(results),
                })
            }
            MessageKind::NewBlockHeader => {
                #[derive(Serialize)]
                struct Data<'a> {
                    header: Go<&'a Header>,
                }
                encode(&Data {
                    header: Go(&block.header),
                })
            }
            MessageKind::NewBlockHeaderSlim => {
                #[derive(Serialize)]
                struct Data {
                    height: Go<i64>,
                    time: Go<Time>,
                }
                encode(&Data {
                    height: Go(height),
                    time: Go(time),
                })
            }
            MessageKind::NewBlockEvents => {
                #[derive(Serialize)]
                struct Data {
                    height: Go<i64>,
                    time: Go<Time>,
                    #[serde(with = "nullable")]
                    events: Vec<abci::Event>,
                    num_txs: Go<usize>,
                }
                encode(&Data {
                    height: Go(height),
                    time: Go(time),
                    events: results.events.clone(),
                    num_txs: Go(block.txs.len()),
                })
            }
            MessageKind::NewEvidence(i) => {
                #[derive(Serialize)]
                struct Data<'a> {
                    height: Go<i64>,
                    evidence: Go<&'a Evidence>,
                }
                encode(&Data {
                    height: Go(height),
                    evidence: Go(&block.evidence[*i]),
                })
            }
            MessageKind::Tx(i) => {
                #[derive(Serialize)]
                #[serde(rename_all = "PascalCase")]
                struct Data<'a> {
                    tx_result: LiveTxResult<'a>,
                }
                encode(&Data {
                    tx_result: LiveTxResult::new(
                        height,
                        *i as u32,
                        &block.txs[*i],
                        &results.tx_results[*i],
                    ),
                })
            }
            MessageKind::ValidatorSetUpdates(updates) => {
                #[derive(Serialize)]
                struct Data {
                    #[serde(with = "go")]
                    validator_updates: Vec<Validator>,
                }
                encode(&Data {
                    validator_updates: updates.clone(),
                })
            }
        }
    }
}

/// What one subscription asks for.
pub enum Wanted {
    /// Whole messages. Keeps the query as the client wrote it.
    Messages(Query, String),
    /// Only the matching events.
    Events(LiveFilter),
}

impl Wanted {
    /// The result to send for a message, if it matches.
    pub fn frame(&self, message: &Message) -> Option<String> {
        #[derive(Serialize)]
        struct Event<'a> {
            query: &'a str,
            data: &'a RawValue,
            events: &'a Events,
        }
        let block = &message.block.block;
        let results = &message.block.results;
        match self {
            Self::Messages(query, text) => {
                query.matches(&message.events).then(|| {
                    encode(&Event {
                        query: text,
                        data: message.data(),
                        events: &message.events,
                    })
                })
            }
            Self::Events(filter) => match message.kind {
                MessageKind::NewBlockEvents => filter.block_frame(
                    block.header.height,
                    block.header.time,
                    &results.events,
                ),
                MessageKind::Tx(i) => filter.tx_frame(
                    block.header.height,
                    i as u32,
                    &hash_text(&block.txs[i]),
                    &results.tx_results[i].events,
                ),
                _ => None,
            },
        }
    }
}

type Published = Arc<Vec<Message>>;

/// Turns blocks into messages once for all subscribers. It listens to the node
/// only while there are some.
#[derive(Default)]
pub struct Hub {
    sender: Mutex<Weak<broadcast::Sender<Published>>>,
}

impl Hub {
    pub fn subscribe(
        &self,
        node: &Arc<dyn ChainBackend>,
    ) -> broadcast::Receiver<Published> {
        let mut current = self.sender.lock().unwrap();
        if let Some(sender) = current.upgrade() {
            if sender.receiver_count() > 0 {
                return sender.subscribe();
            }
        }
        let (sender, receiver) = broadcast::channel(BLOCK_BUFFER);
        let sender = Arc::new(sender);
        *current = Arc::downgrade(&sender);
        let mut blocks = Blocks::new(node.clone());
        tokio::spawn(async move {
            // Fails once nobody listens. Subscribers see the end of the node
            // when the sender goes.
            while let Some(block) = blocks.next().await {
                if sender.send(Arc::new(messages(&block))).is_err() {
                    break;
                }
            }
        });
        receiver
    }
}
