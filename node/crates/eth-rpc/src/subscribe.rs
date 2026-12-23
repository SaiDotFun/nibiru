//! `eth_subscribe` over WebSocket.
//!
//! One task derives each new block once and sends it to all connections. A
//! connection that misses a block is closed, so a client never has a gap that
//! it does not know of.

use std::collections::HashMap;
use std::sync::{Arc, Weak};
use std::time::Duration;

use alloy_primitives::B256;
use axum::extract::ws::{Message, WebSocket};
use futures::stream::FuturesUnordered;
use futures::{SinkExt, StreamExt};
use nibiru_node_rpc::jsonrpc::{encode, reply, Call, Request, RpcError};
use nibiru_search_evm::{rpc::log_json, Filter, Log};
use serde_json::value::RawValue;
use serde_json::{json, Value};
use tokio::sync::broadcast::{self, error::RecvError};
use tokio::time::timeout;

use crate::api::{matches, EthApi, EvmView};
use crate::error::{failed, Result};
use crate::filters::new_id;
use crate::params::{self as p, BlockRef, BlockTag, Params};
use crate::server::Server;

/// Blocks that a connection may be behind.
const HEADS: usize = 64;
/// Calls of one connection that run at the same time.
const CALLS: usize = 16;
const SUBSCRIPTIONS: usize = 100;
/// A client that does not take a message for this long is gone.
const WRITE_TIME: Duration = Duration::from_secs(10);
const PING: Duration = Duration::from_secs(30);

/// What subscribers may want of a block.
pub(crate) struct Head {
    header: Value,
    txs: Vec<B256>,
    logs: Vec<Log>,
}

/// `None` stands for a block that could not be read.
pub(crate) type Heads = broadcast::Sender<Option<Arc<Head>>>;

/// Starts the task that follows the chain. It ends with `api`.
pub(crate) fn follow(api: &Arc<EthApi>) -> Heads {
    let (heads, _) = broadcast::channel(HEADS);
    tokio::spawn(run(Arc::downgrade(api), heads.clone()));
    heads
}

async fn run(api: Weak<EthApi>, heads: Heads) {
    let Some(mut blocks) = api.upgrade().map(|a| a.subscribe()) else {
        return;
    };
    let mut next = None;
    loop {
        let block = match blocks.recv().await {
            Ok(block) => block,
            // The next block shows which ones are missing.
            Err(RecvError::Lagged(_)) => continue,
            Err(RecvError::Closed) => return,
        };
        let Some(api) = api.upgrade() else { return };
        let height = block.block.header.height as u64;
        let first = next.unwrap_or(height);
        next = Some(height + 1);
        if heads.receiver_count() == 0 {
            continue;
        }
        for missed in first..height {
            let at = BlockRef::Tag(BlockTag::Number(missed));
            send(&api, &heads, api.view(at).await).await;
        }
        send(&api, &heads, api.committed(&block)).await;
    }
}

async fn send(api: &EthApi, heads: &Heads, view: Result<EvmView>) {
    let head = match view {
        Err(_) => None,
        Ok(view) => {
            let receipts = view.evm.receipts.iter();
            Some(Arc::new(Head {
                header: api.header_json(&view).await,
                txs: receipts.map(|r| B256::new(r.tx_hash)).collect(),
                logs: view.evm.logs,
            }))
        }
    };
    // Fails if the last subscriber just left.
    let _ = heads.send(head);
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

    fn results(&self, head: &Head) -> Vec<Value> {
        match self {
            Self::Heads => vec![head.header.clone()],
            Self::Txs => head.txs.iter().map(|h| json!(h)).collect(),
            Self::Logs(filter) => {
                let logs = head.logs.iter().filter(|l| matches(filter, l));
                logs.map(log_json).collect()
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
    loop {
        let out: Vec<Message> = tokio::select! {
            // Stops reading while enough calls run, so the client waits.
            message = stream.next(), if calls.len() < CALLS => {
                let body = match message {
                    Some(Ok(Message::Text(text))) => text.into(),
                    Some(Ok(Message::Binary(bytes))) => bytes,
                    Some(Ok(Message::Ping(_) | Message::Pong(_))) => continue,
                    _ => return,
                };
                match own_call(&body) {
                    Some(call) => vec![answer(&call, &mut topics)],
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
                vec![Message::Text(reply.into())]
            }
            head = heads.recv() => match head {
                Ok(Some(head)) => notifications(&topics, &head),
                // Nobody here missed anything.
                _ if topics.is_empty() => continue,
                _ => return,
            },
            _ = ping.tick() => vec![Message::Ping(Default::default())],
        };
        for message in out {
            match timeout(WRITE_TIME, sink.send(message)).await {
                Ok(Ok(())) => {}
                _ => return,
            }
        }
    }
}

/// The call, if it is about subscriptions, which belong to the connection.
fn own_call(body: &[u8]) -> Option<Call> {
    match Request::parse(body, 0) {
        Ok(Request::Single(c))
            if c.method == "eth_subscribe"
                || c.method == "eth_unsubscribe" =>
        {
            Some(c)
        }
        _ => None,
    }
}

fn answer(call: &Call, topics: &mut Topics) -> Message {
    let result = change(call, topics);
    let raw = |v: Value| RawValue::from_string(v.to_string()).map_err(failed);
    let result: Result<Box<RawValue>> = result.and_then(raw);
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
    if topics.len() >= SUBSCRIPTIONS {
        return Err(failed("too many subscriptions on this connection"));
    }
    let id = new_id();
    topics.insert(id.clone(), topic);
    Ok(json!(id))
}

fn notifications(topics: &Topics, head: &Head) -> Vec<Message> {
    let mut out = vec![];
    for (id, topic) in topics {
        for result in topic.results(head) {
            let message = json!({
                "jsonrpc": "2.0",
                "method": "eth_subscription",
                "params": {"subscription": id, "result": result},
            });
            out.push(Message::Text(encode(&message).into()));
        }
    }
    out
}
