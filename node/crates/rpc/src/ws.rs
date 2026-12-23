//! JSON-RPC over WebSocket, with subscriptions.

use std::collections::HashMap;
use std::sync::Arc;
use std::time::Duration;

use axum::extract::ws::rejection::WebSocketUpgradeRejection;
use axum::extract::ws::{Message, WebSocket, WebSocketUpgrade};
use axum::extract::State;
use axum::response::{IntoResponse, Response};
use axum::Extension;
use futures_util::{SinkExt, StreamExt};
use serde_json::value::RawValue;
use tokio::sync::broadcast::error::RecvError;
use tokio::sync::mpsc;
use tokio::task::JoinHandle;

use crate::events::Wanted;
use crate::filter::LiveFilter;
use crate::jsonrpc::{encode, reply, BadRequest, RpcError};
use crate::methods::{Kind, Method, Output};
use crate::query::Query;
use crate::server::{client_number, read_calls, success, Server};
use crate::transport::Connection;
use crate::{Args, Failure};

/// Messages that wait for one client.
const QUEUE: usize = 200;
/// A client that sends nothing for this long, not even a pong, is gone.
const READ_TIME: Duration = Duration::from_secs(30);
const PING_PERIOD: Duration = Duration::from_secs(27);
const WRITE_TIME: Duration = Duration::from_secs(10);
const EXITED: &str = "CometBFT exited";

pub async fn upgrade(
    State(server): State<Arc<Server>>,
    connection: Option<Extension<Connection>>,
    upgrade: Result<WebSocketUpgrade, WebSocketUpgradeRejection>,
) -> Response {
    let Ok(upgrade) = upgrade else {
        return (axum::http::StatusCode::BAD_REQUEST, "Bad Request\n")
            .into_response();
    };
    let client = connection.map_or(0, |c| client_number(c.client));
    let limit = server.config.http.body_bytes;
    upgrade
        .max_message_size(limit)
        .max_frame_size(limit)
        .on_upgrade(move |socket| run(server, socket, client))
}

async fn run(server: Arc<Server>, socket: WebSocket, client: u64) {
    let mut stopping = server.stopping.subscribe();
    let (mut sink, mut stream) = socket.split();
    let (out, mut waiting) = mpsc::channel::<String>(QUEUE);
    let mut writer = tokio::spawn(async move {
        let mut ping = tokio::time::interval(PING_PERIOD);
        ping.tick().await;
        loop {
            let message = tokio::select! {
                next = waiting.recv() => match next {
                    Some(text) => Message::Text(text.into()),
                    None => break,
                },
                _ = ping.tick() => Message::Ping(Default::default()),
            };
            let sent = tokio::time::timeout(WRITE_TIME, sink.send(message));
            if !matches!(sent.await, Ok(Ok(()))) {
                break;
            }
        }
    });
    let mut session = Session {
        server,
        client,
        out,
        active: HashMap::new(),
    };
    loop {
        // Calls run one after the other, so this waits for each.
        let stops = async {
            let _ = stopping.wait_for(|stopping| *stopping).await;
        };
        let next = tokio::select! {
            next = tokio::time::timeout(READ_TIME, stream.next()) => next,
            _ = &mut writer => return,
            () = stops => {
                // Clients take this as the sign to subscribe again. CosmJS does
                // not notice that its connection closed.
                if session.cancel_all().await.is_ok() {
                    drop(session);
                    let _ = tokio::time::timeout(WRITE_TIME, writer).await;
                }
                return;
            }
        };
        let Ok(Some(Ok(message))) = next else { break };
        let done = match message {
            Message::Text(text) => session.answer(text.as_bytes()).await,
            Message::Binary(bytes) => session.answer(&bytes).await,
            Message::Close(_) => break,
            _ => Ok(()),
        };
        if done.is_err() {
            break;
        }
    }
    writer.abort();
}

struct Session {
    server: Arc<Server>,
    client: u64,
    out: mpsc::Sender<String>,
    /// The subscriptions of this connection by key.
    active: HashMap<String, Active>,
}

struct Active {
    id: Box<RawValue>,
    /// Its frames do not name the query, so no other may share the ID.
    exclusive: bool,
    relay: JoinHandle<()>,
}

impl Drop for Active {
    fn drop(&mut self) {
        self.relay.abort();
    }
}

/// The connection is closed.
struct Closed;

impl Session {
    async fn send(&self, message: String) -> Result<(), Closed> {
        self.out.send(message).await.map_err(|_| Closed)
    }

    /// Tells the client that its subscriptions end with the node.
    async fn cancel_all(&mut self) -> Result<(), Closed> {
        for (_, mut active) in std::mem::take(&mut self.active) {
            // No event may follow the notice. A relay that had ended has sent
            // its own.
            active.relay.abort();
            if (&mut active.relay).await.is_err() {
                self.send(canceled(&active.id, EXITED)).await?;
            }
        }
        Ok(())
    }

    async fn answer(&mut self, message: &[u8]) -> Result<(), Closed> {
        // Go reads the first JSON value and ignores the rest.
        let first = serde_json::Deserializer::from_slice(message)
            .into_iter::<Box<RawValue>>()
            .next();
        let call = match first {
            Some(Ok(value)) if value.get().starts_with('[') => {
                Err(BadRequest::Json(
                    "json: cannot unmarshal array into Go value of type \
                     types.rpcRequest"
                        .into(),
                ))
            }
            Some(Ok(value)) => read_calls(value.get().as_bytes(), 1),
            Some(Err(e)) => Err(BadRequest::Json(match e.is_eof() {
                true => "unexpected EOF".into(),
                false => e.to_string(),
            })),
            None => Err(BadRequest::Json("EOF".into())),
        };
        let call = match call.map(|mut calls| calls.pop()) {
            Ok(call) => call,
            Err(BadRequest::Json(why)) => {
                let why = format!("error unmarshaling request: {why}");
                return self.send(reply(None, Err(&RpcError::parse(why)))).await;
            }
            Err(BadRequest::BatchTooLong) => None,
        };
        let Some(call) = call else { return Ok(()) };
        let Some(id) = call.id else { return Ok(()) };
        let Some(method) = Method::find(&call.method) else {
            let error = RpcError::method_not_found();
            return self.send(reply(Some(&id), Err(&error))).await;
        };
        let names = &method.args[..method.positional];
        let result = match Args::from_json(call.params.as_deref(), names) {
            Ok(args) if method.kind == Kind::Subscription => {
                match method.name {
                    "subscribe" => match self.subscribe(&id, &args) {
                        // The reply goes first, then the events.
                        Ok((result, key, start)) => {
                            self.send(success(&id, Some(&result))).await?;
                            self.active.insert(key, start());
                            return Ok(());
                        }
                        Err(e) => Err(e),
                    },
                    "unsubscribe" => self.unsubscribe(&args).await,
                    _ => self.unsubscribe_all().await,
                }
            }
            Ok(args) => self.server.call(method, args, self.client).await,
            Err(e) => Err(Failure::Params(e)),
        };
        // The code for bad arguments differs from HTTP.
        let error = match result {
            Ok(result) => {
                return self.send(success(&id, result.as_deref())).await;
            }
            Err(Failure::Params(e)) => RpcError::internal(format!(
                "error converting json params to arguments: {e}"
            )),
            Err(Failure::Call(e)) => RpcError::internal(e),
        };
        self.send(reply(Some(&id), Err(&error))).await
    }

    /// Returns the reply, the key and what starts the events.
    #[allow(clippy::type_complexity)]
    fn subscribe(
        &mut self,
        id: &RawValue,
        args: &Args,
    ) -> Result<(String, String, impl FnOnce() -> Active), Failure> {
        self.active.retain(|_, active| !active.relay.is_finished());
        let (key, wanted) = wanted(args, Query::parse)?;
        let place = self.server.clients.enter(self.client, &self.server.config);
        let place = place?;
        let (key, wanted) = (key, wanted.map_err(Failure::Call)?);
        let exclusive = matches!(wanted, Wanted::Events(_));
        for active in self.active.values() {
            if active.id.get() == id.get() && (exclusive || active.exclusive) {
                let id: String = serde_json::from_str(id.get())
                    .unwrap_or_else(|_| id.get().into());
                return Err(Failure::Call(format!(
                    "subscription ID {id} is already active on this connection"
                )));
            }
        }
        if self.active.contains_key(&key) {
            return Err(Failure::Call("already subscribed".into()));
        }
        let result = match exclusive {
            true => encode(&serde_json::json!({ "query": key })),
            false => "{}".into(),
        };
        let mut blocks = self.server.hub.subscribe(&self.server.node);
        let (id, out) = (id.to_owned(), self.out.clone());
        let start = move || {
            let own_id = id.clone();
            let relay = tokio::spawn(async move {
                let _place = place;
                let why = loop {
                    let messages = match blocks.recv().await {
                        Ok(messages) => messages,
                        // The client reads too slowly.
                        Err(RecvError::Lagged(_)) => {
                            break "internal subscription event buffer is out \
                                   of capacity"
                        }
                        Err(RecvError::Closed) => break EXITED,
                    };
                    for message in messages.iter() {
                        let Some(frame) = wanted.frame(message) else {
                            continue;
                        };
                        let frame = success(&id, Some(&frame));
                        if out.send(frame).await.is_err() {
                            return;
                        }
                    }
                };
                let _ = out.send(canceled(&id, why)).await;
            });
            Active {
                id: own_id,
                exclusive,
                relay,
            }
        };
        Ok((result, key, start))
    }

    async fn unsubscribe(&mut self, args: &Args) -> Output {
        let (key, wanted) = wanted(args, Query::parse_canonical)?;
        wanted.map_err(Failure::Call)?;
        match self.active.remove(&key) {
            Some(active) => stop(active).await,
            None => Err(Failure::Call("subscription not found".into())),
        }
    }

    async fn unsubscribe_all(&mut self) -> Output {
        self.active.retain(|_, active| !active.relay.is_finished());
        if self.active.is_empty() {
            return Err(Failure::Call("subscription not found".into()));
        }
        for (_, active) in self.active.drain() {
            stop(active).await?;
        }
        Ok(Some("{}".into()))
    }
}

fn canceled(id: &RawValue, why: &str) -> String {
    let why = format!("subscription was canceled (reason: {why})");
    reply(Some(id), Err(&RpcError::server(why)))
}

/// Waits for the end of the events, so that none follows the reply.
async fn stop(mut active: Active) -> Output {
    active.relay.abort();
    let _ = (&mut active.relay).await;
    Ok(Some("{}".into()))
}

/// What the arguments of a subscription ask for, with its key. The inner error
/// comes after the check of the client's limits.
#[allow(clippy::type_complexity)]
fn wanted(
    args: &Args,
    parse: impl Fn(&str) -> Result<Query, String>,
) -> Result<(String, Result<Wanted, String>), Failure> {
    let query = args.string("query").map_err(Failure::Params)?;
    let filter = args.text("filter");
    let slim = args.bool("slim").map_err(Failure::Params)?;
    let read = || match (query, filter) {
        (None, None) | (Some(_), Some(_)) => {
            Err("provide exactly one of query or filter".to_string())
        }
        (None, Some(_)) if slim => Err("slim requires a string query".into()),
        (None, Some(filter)) => {
            let filter = LiveFilter::parse(filter)?;
            Ok((filter.key(), Wanted::Events(filter)))
        }
        (Some(text), None) => {
            let query = parse(&text)?;
            if slim {
                let filter = LiveFilter::from_query(&query)?;
                let key = format!("slim:{:?}", query.to_string());
                return Ok((key, Wanted::Events(filter)));
            }
            Ok((query.to_string(), Wanted::Messages(query, text)))
        }
    };
    Ok(match read() {
        Ok((key, wanted)) => (key, Ok(wanted)),
        Err(e) => (String::new(), Err(e)),
    })
}

#[cfg(test)]
#[path = "ws_test.rs"]
pub(crate) mod tests;
