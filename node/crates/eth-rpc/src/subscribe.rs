//! `eth_subscribe` over WebSocket.
//!
//! One task derives each new block once and sends it to all connections. A
//! connection that misses a block is closed, so a client never has a gap that
//! it does not know of.

use std::collections::HashMap;
use std::sync::{Arc, Weak};
use std::time::{Duration, Instant};

use alloy_primitives::B256;
use axum::extract::ws::{Message, WebSocket};
use futures::stream::{FuturesUnordered, SplitSink};
use futures::{SinkExt, StreamExt};
use nibiru_bft_state::CommittedBlock;
use nibiru_node_rpc::jsonrpc::{reply, RpcError};
use nibiru_search_evm::{rpc::log_json, Bloom, Filter, Log};
use serde_json::value::RawValue;
use serde_json::{json, Value};
use tokio::sync::broadcast::{self, error::RecvError};
use tokio::sync::Semaphore;
use tokio::time::timeout;

use crate::api::{matches, may_match, raw, EthApi, EvmView};
use crate::error::{failed, Result};
use crate::filters::new_id;
use crate::params::{self as p, BlockRef, BlockTag, Params};
use crate::server::{Call, Server};

/// Blocks that a connection may be behind.
const HEADS: usize = 64;
/// Calls to the node for a new block at a time, apart from those of requests.
const READS: usize = 4;
/// Calls of one connection that run at the same time.
const CALLS: usize = 16;
const SUBSCRIPTIONS: usize = 100;
/// Addresses and topics in all log subscriptions of a connection.
const FILTER_ITEMS: usize = 10_000;
/// A client that does not take a message for this long is gone.
const WRITE_TIME: Duration = Duration::from_secs(10);
const PING: Duration = Duration::from_secs(30);
/// A client that sends nothing for this long, not even a pong, is gone.
const SILENCE: Duration = Duration::from_secs(90);

/// What subscribers may want of a block, as JSON that all of them share.
pub(crate) struct Head {
    pub header: Box<RawValue>,
    pub txs: Vec<Box<RawValue>>,
    pub logs: Vec<(Log, Box<RawValue>)>,
    pub bloom: Bloom,
}

/// `None` stands for a block that could not be read.
pub(crate) type Heads = broadcast::Sender<Option<Arc<Head>>>;

/// Starts the task that follows the chain. It ends with `api`.
pub(crate) fn follow(api: &Arc<EthApi>) -> Heads {
    let (heads, _) = broadcast::channel(HEADS);
    // Subscribed here, so that no block passes before the task starts.
    let blocks = api.subscribe();
    tokio::spawn(run(blocks, Arc::downgrade(api), heads.clone()));
    heads
}

pub(crate) async fn run(
    mut blocks: broadcast::Receiver<Arc<CommittedBlock>>,
    api: Weak<EthApi>,
    heads: Heads,
) {
    let reads = Arc::new(Semaphore::new(READS));
    let mut next = None;
    // Blocks that were dropped before the first one arrived.
    let mut dropped = 0;
    loop {
        let block = match blocks.recv().await {
            Ok(block) => block,
            // The next block shows which ones are missing.
            Err(RecvError::Lagged(n)) => {
                dropped += n;
                continue;
            }
            Err(RecvError::Closed) => return,
        };
        let Some(api) = api.upgrade() else { return };
        let api = api.with_reads(reads.clone());
        let height = block.block.header.height as u64;
        let first = next.unwrap_or(height.saturating_sub(dropped));
        next = Some(height + 1);
        if heads.receiver_count() == 0 {
            continue;
        }
        for missed in first..height {
            let at = BlockRef::Tag(BlockTag::Number(missed));
            send(&api, &heads, api.view(at).await).await;
        }
        send(&api, &heads, api.committed(&block).await).await;
    }
}

async fn send(api: &EthApi, heads: &Heads, view: Result<EvmView>) {
    let head = match view {
        Ok(view) => head(api, view).await,
        Err(e) => Err(e),
    };
    // Fails if the last subscriber just left.
    let _ = heads.send(head.ok().map(Arc::new));
}

async fn head(api: &EthApi, view: EvmView) -> Result<Head> {
    let header = raw(&api.header_json(&view).await)?;
    let receipts = view.evm.receipts.iter();
    let txs = receipts.map(|r| raw(&json!(B256::new(r.tx_hash))));
    let txs = txs.collect::<Result<_>>()?;
    let logs = view.evm.logs.into_iter().map(|log| {
        let json = raw(&log_json(&log))?;
        Ok((log, json))
    });
    Ok(Head {
        bloom: view.evm.bloom,
        header,
        txs,
        logs: logs.collect::<Result<_>>()?,
    })
}

enum Topic {
    Heads,
    Txs,
    Logs(Filter),
}

impl Topic {
    fn parse(a: &Params) -> Result<Self> {
        match a.required(0, p::text_owned)?.as_str() {
            "newHeads" => Ok(Self::Heads),
            // Like the Go node, this reports transactions of new blocks.
            "newPendingTransactions" => Ok(Self::Txs),
            "logs" => {
                let filter = a.optional(1, p::log_query)?;
                Ok(Self::Logs(filter.map(|(_, f)| f).unwrap_or(Filter {
                    addresses: vec![],
                    topics: vec![],
                })))
            }
            other => Err(failed(format!("unsupported method {other}"))),
        }
    }

    fn items(&self) -> usize {
        match self {
            Self::Logs(f) => {
                f.addresses.len() + f.topics.iter().map(Vec::len).sum::<usize>()
            }
            _ => 0,
        }
    }

    /// The results for one block, which are read one at a time.
    fn results<'a>(
        &'a self,
        head: &'a Head,
    ) -> Box<dyn Iterator<Item = &'a RawValue> + Send + 'a> {
        match self {
            Self::Heads => Box::new(std::iter::once(&*head.header)),
            Self::Txs => Box::new(head.txs.iter().map(|t| &**t)),
            // The logs that `eth_getLogs` finds in this block.
            Self::Logs(filter) if !may_match(filter, &head.bloom) => {
                Box::new(std::iter::empty())
            }
            Self::Logs(filter) => {
                let logs = head.logs.iter();
                let logs = logs.filter(|(log, _)| matches(filter, log));
                Box::new(logs.map(|(_, json)| &**json))
            }
        }
    }
}

type Topics = HashMap<String, Topic>;

/// Serves one connection until it ends.
pub(crate) async fn serve(server: Arc<Server>, socket: WebSocket) {
    let mut heads = server.heads.subscribe();
    let (mut sink, mut stream) = socket.split();
    let mut topics = Topics::new();
    let mut calls = FuturesUnordered::new();
    let mut ping = tokio::time::interval(PING);
    let mut heard = Instant::now();
    loop {
        let out: Message = tokio::select! {
            // Stops reading while enough calls run, so the client waits.
            message = stream.next(), if calls.len() < CALLS => {
                heard = Instant::now();
                let body = match message {
                    Some(Ok(Message::Text(text))) => text.into(),
                    Some(Ok(Message::Binary(bytes))) => bytes,
                    Some(Ok(Message::Ping(_) | Message::Pong(_))) => continue,
                    _ => return,
                };
                match own_call(&body) {
                    Some(call) => answer(&call, &mut topics),
                    None => {
                        let server = server.clone();
                        calls.push(async move {
                            server.answer_within_limits(&body).await
                        });
                        continue;
                    }
                }
            }
            Some(reply) = calls.next(), if !calls.is_empty() => {
                if reply.is_empty() {
                    continue;
                }
                Message::Text(reply.into())
            }
            head = heads.recv() => match head {
                Ok(Some(head)) => {
                    // One at a time: many subscriptions to a large block
                    // would fill the memory together.
                    for (id, topic) in &topics {
                        for result in topic.results(&head) {
                            let message = notification(id, result);
                            if !write(&mut sink, message).await {
                                return;
                            }
                        }
                    }
                    continue;
                }
                // Nobody here missed anything.
                _ if topics.is_empty() => continue,
                _ => return,
            },
            _ = ping.tick() => {
                // While it does not read, silence says nothing.
                if calls.len() < CALLS && heard.elapsed() > SILENCE {
                    return;
                }
                Message::Ping(Default::default())
            }
        };
        if !write(&mut sink, out).await {
            return;
        }
    }
}

/// Whether the client took the message.
async fn write(
    sink: &mut SplitSink<WebSocket, Message>,
    message: Message,
) -> bool {
    matches!(timeout(WRITE_TIME, sink.send(message)).await, Ok(Ok(())))
}

fn notification(id: &str, result: &RawValue) -> Message {
    // An ID is hexadecimal, so it needs no escapes.
    Message::Text(
        format!(
            "{{\"jsonrpc\":\"2.0\",\"method\":\"eth_subscription\",\
             \"params\":{{\"subscription\":\"{id}\",\"result\":{result}}}}}"
        )
        .into(),
    )
}

/// The call, if it is about subscriptions, which belong to the connection.
fn own_call(body: &[u8]) -> Option<Call> {
    let call: Call = serde_json::from_slice(body).ok()?;
    let own = ["eth_subscribe", "eth_unsubscribe"].contains(&&*call.method);
    (own && call.is_valid() && call.id.is_some()).then_some(call)
}

fn answer(call: &Call, topics: &mut Topics) -> Message {
    let result = change(call, topics).and_then(|v| raw(&v));
    let id = call.id.as_deref();
    let text = match &result {
        Ok(value) => reply(id, Ok(value)),
        Err(e) => reply(id, Err::<&RawValue, &RpcError>(e)),
    };
    Message::Text(text.into())
}

fn change(call: &Call, topics: &mut Topics) -> Result<Value> {
    let params = match &call.params {
        None => Value::Null,
        Some(raw) => serde_json::from_str(raw.get()).map_err(failed)?,
    };
    if call.method == "eth_unsubscribe" {
        let id = Params::new(&params, 1)?.required(0, p::text_owned)?;
        return Ok(json!(topics.remove(&id).is_some()));
    }
    let topic = Topic::parse(&Params::new(&params, 2)?)?;
    let items: usize = topics.values().map(Topic::items).sum();
    if topics.len() >= SUBSCRIPTIONS || items + topic.items() > FILTER_ITEMS {
        return Err(failed("too many subscriptions on this connection"));
    }
    let id = new_id();
    topics.insert(id.clone(), topic);
    Ok(json!(id))
}
