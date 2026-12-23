//! WebSocket clients: `/websocket` of the RPC, and the EVM WebSocket port.

use std::collections::HashMap;
use std::net::IpAddr;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use axum::extract::ws::{
    CloseFrame, Message as Frame, WebSocket, WebSocketUpgrade,
};
use axum::extract::FromRequestParts;
use axum::response::Response;
use futures_util::stream::SplitSink;
use futures_util::{SinkExt, StreamExt};
use hyper::http::request::Parts;
use hyper::StatusCode;
use prometheus::HistogramVec;
use tokio::sync::{mpsc, Notify};
use tracing::info;

use crate::cache::{Fresh, Front, Got, Share, State};
use crate::config::{unlimited, Action};
use crate::cors::Origins;
use crate::http::{error, Cached, Exchange, Shared, COOLDOWN};
use crate::hub::{Client, Hub};
use crate::jsonrpc::{failure, find, label, Answer, COOLDOWN_CODE, LABELS};
use crate::message::{
    wanted, Bad, Call, Id, Message, INVALID, PARSE_ERROR, RATE_LIMITED,
    UNAUTHORIZED, UPSTREAM_ERROR,
};
use crate::rules::{CachePolicy, CallMatch, Rule, Rules, Section};
use crate::transport::{self, Stop};

const WRITE_LIMIT: Duration = Duration::from_secs(10);
const GOING_AWAY: u16 = 1001;

/// Counts the connections of each address, over all WebSocket ports.
pub struct Admission {
    limit: usize,
    open: Mutex<HashMap<IpAddr, usize>>,
}

struct Slot(Arc<Admission>, IpAddr);

impl Admission {
    pub fn new(limit: usize) -> Arc<Self> {
        Arc::new(Self {
            limit: unlimited(limit),
            open: Mutex::default(),
        })
    }

    fn take(self: &Arc<Self>, ip: IpAddr) -> Option<Slot> {
        let mut open = self.open.lock().unwrap();
        let count = open.entry(ip).or_default();
        if *count >= self.limit {
            return None;
        }
        *count += 1;
        Some(Slot(self.clone(), ip))
    }
}

impl Drop for Slot {
    fn drop(&mut self) {
        let mut open = self.0.open.lock().unwrap();
        if let Some(count) = open.get_mut(&self.1) {
            *count -= 1;
            if *count == 0 {
                open.remove(&self.1);
            }
        }
    }
}

pub struct WsProxy {
    /// Also the name of its part of the cache. HTTP calls with the same rules
    /// share it.
    pub name: &'static str,
    pub shared: Arc<Shared>,
    pub hub: Arc<Hub>,
    pub section: fn(&Rules) -> &Section<CallMatch>,
    pub origins: Origins,
    pub admission: Arc<Admission>,
    pub stop: Stop,
    durations: HistogramVec,
    front: Arc<Front<Option<Arc<Message>>, Cached>>,
}

impl WsProxy {
    pub fn new(
        name: &'static str,
        shared: Arc<Shared>,
        hub: Arc<Hub>,
        section: fn(&Rules) -> &Section<CallMatch>,
        origins: Origins,
        admission: Arc<Admission>,
        stop: Stop,
    ) -> Self {
        let metric = format!("websocket_{name}");
        Self {
            durations: shared.metrics.durations(&metric, &LABELS),
            front: Front::new(shared.store.clone()),
            name,
            shared,
            hub,
            section,
            origins,
            admission,
            stop,
        }
    }

    pub async fn upgrade(
        self: &Arc<Self>,
        client: transport::Client,
        parts: &mut Parts,
        exchange: Exchange,
    ) -> Response {
        let source = exchange.source;
        let Some(slot) = self.admission.take(source) else {
            let status = StatusCode::TOO_MANY_REQUESTS;
            return error(status, "Too Many Requests");
        };
        let Ok(upgrade) = WebSocketUpgrade::from_request_parts(parts, &()).await
        else {
            return error(StatusCode::BAD_REQUEST, "Bad Request");
        };
        let host = exchange.host.to_str().unwrap_or("");
        if !self.origins.allow(exchange.origin(), host) {
            return error(StatusCode::FORBIDDEN, "Forbidden");
        }
        client.upgrade();
        let limit = self.shared.config.server.ws_read_limit();
        let proxy = self.clone();
        upgrade
            .read_buffer_size(4096)
            .max_message_size(limit)
            .max_frame_size(limit)
            .on_upgrade(move |socket| async move {
                proxy.run(socket, source).await;
                drop(slot);
            })
    }

    async fn run(self: Arc<Self>, socket: WebSocket, source: IpAddr) {
        let (sink, mut frames) = socket.split();
        let (client, queue) = Client::new();
        let end = Arc::new(Notify::new());
        let mut writer =
            tokio::spawn(write(sink, queue, client.clone(), end.clone()));
        let mut stop = self.stop.clone();
        let mut stopping = false;
        loop {
            let frame = tokio::select! {
                frame = frames.next() => frame,
                _ = client.close.notified() => break,
                _ = stop.wait() => {
                    stopping = true;
                    break;
                }
            };
            match frame {
                Some(Ok(Frame::Text(text))) => {
                    self.handle(&client, text.as_str(), source).await;
                }
                Some(Ok(Frame::Binary(bytes))) => {
                    let text = String::from_utf8_lossy(&bytes);
                    self.handle(&client, &text, source).await;
                }
                Some(Ok(Frame::Ping(_) | Frame::Pong(_))) => {}
                Some(Ok(Frame::Close(_)) | Err(_)) | None => break,
            }
        }
        end.notify_one();
        let second = Duration::from_secs(1);
        match tokio::time::timeout(second, &mut writer).await {
            Ok(Ok(Some(mut sink))) => {
                let frame = stopping.then(|| CloseFrame {
                    code: GOING_AWAY,
                    reason: "server shutting down".into(),
                });
                let close = sink.send(Frame::Close(frame));
                let _ = tokio::time::timeout(second, close).await;
            }
            Ok(_) => {}
            Err(_) => writer.abort(),
        }
        self.hub.leave(&client).await;
    }

    async fn handle(&self, client: &Arc<Client>, text: &str, source: IpAddr) {
        let start = Instant::now();
        let refuse = |error, id: Id| client.send(failure(error, Some(&id)));
        let message = match Message::read(text) {
            Ok(message) => message,
            Err(Bad::Json) => return refuse(PARSE_ERROR, Id::Null).await,
            Err(Bad::Message) => return refuse(INVALID, Id::Null).await,
        };
        let call = match Call::new(message) {
            Ok(call) => Arc::new(call),
            Err(Some(id)) => return refuse(INVALID, id).await,
            Err(None) => return,
        };
        let rules = self.shared.rules();
        let (rule, mut action) = find((self.section)(&rules), &call);
        let id = call.message.id.as_ref();
        let mut state = State::Miss;
        let answer = if rule.is_some_and(|r| r.take(source).is_err()) {
            action = Action::Deny;
            Some(failure(RATE_LIMITED, id))
        } else if action == Action::Deny {
            Some(failure(UNAUTHORIZED, id))
        } else if call.subscribes() {
            let answer = self.hub.subscription(client, &call).await;
            let now = self.shared.rules();
            if !Arc::ptr_eq(&now, &rules) {
                // The rules changed after they were asked about this one.
                self.revoke(&now).await;
            }
            answer.map(|a| a.text(id))
        } else {
            let policy = rule.and_then(|r| Some((r, r.cache.as_ref()?)));
            Some(match policy.filter(|_| id.is_some()) {
                Some((rule, policy)) => {
                    let (text, from) = self.cached(&call, rule, policy).await;
                    state = from;
                    text
                }
                None => match self.hub.request(&call.message).await {
                    Some(answer) => answer.text(id),
                    None => failure(UPSTREAM_ERROR, id),
                },
            })
        };
        if let Some(text) = answer.filter(|_| id.is_some()) {
            client.send(text).await;
        }
        let duration = start.elapsed();
        let rule_id = rule.map_or("default", |r| &r.id);
        if self.shared.config.metrics.enable {
            self.durations
                .with_label_values(&[
                    label(rule, &call),
                    state.as_str(),
                    action.as_str(),
                    rule_id,
                    "",
                ])
                .observe(duration.as_secs_f64());
        }
        info!(
            handler = self.name,
            r#type = "websocket",
            id = id.map(tracing::field::display),
            method = call.method(),
            cache = state.as_str(),
            duration = duration.as_nanos() as u64,
            %source,
            rule_id,
            "request {}",
            if action == Action::Allow { "allowed" } else { "denied" },
        );
    }

    async fn cached(
        &self,
        call: &Arc<Call>,
        rule: &Rule<CallMatch>,
        policy: &CachePolicy,
    ) -> (String, State) {
        let id = call.message.id.as_ref();
        let parts = call.key(rule.fingerprint, false);
        let key = self.shared.store.key(self.name, parts);
        let fetch = |_| {
            let (hub, call) = (self.hub.clone(), call.clone());
            let policy = policy.clone();
            async move {
                let answer = hub.request(&call.message).await.map(Arc::new);
                let share = match &answer {
                    Some(answer) if wanted(answer, &policy) => {
                        let message = Message::clone(answer);
                        Share::Store(Answer::put(message, policy.stale))
                    }
                    _ => Share::No,
                };
                Fresh {
                    whole: answer,
                    share,
                    timed_out: false,
                }
            }
        };
        let text = |cached: Cached| match cached {
            Cached::Call(answer) => answer.message.text(id),
            // Its key has the name of another proxy.
            _ => failure(UPSTREAM_ERROR, id),
        };
        if let Some(found) = self.front.look(key, policy, fetch) {
            return (text(found.value), found.state);
        }
        let got = match policy.coalesce {
            true => self.front.fetch(key, policy, fetch).await,
            false => Got::Alone,
        };
        let answer = match got {
            Got::Found(found) => return (text(found.value), found.state),
            Got::Shared(_, Some(value)) => text(value),
            Got::Cooldown(..) => failure((COOLDOWN_CODE, COOLDOWN), id),
            Got::Own(Some(answer)) => answer.text(id),
            Got::Own(None) | Got::Shared(_, None) | Got::Lost => {
                failure(UPSTREAM_ERROR, id)
            }
            Got::Alone => {
                let fresh = fetch(false).await;
                if let Share::Store(put) = fresh.share {
                    self.shared.store.set(key, put, policy.ttl);
                }
                match fresh.whole {
                    Some(answer) => answer.text(id),
                    None => failure(UPSTREAM_ERROR, id),
                }
            }
        };
        (answer, State::Miss)
    }

    /// Ends the subscriptions that these rules do not allow.
    pub async fn revoke(&self, rules: &Rules) {
        let section = (self.section)(rules);
        let allowed = |call: &Call| find(section, call).1 == Action::Allow;
        self.hub.revoke(allowed).await;
    }
}

type Sink = SplitSink<WebSocket, Frame>;

/// Writes what the client gets, in order. Returns the sink at the end, and
/// nothing if the connection is broken.
async fn write(
    mut sink: Sink,
    mut queue: mpsc::Receiver<String>,
    client: Arc<Client>,
    end: Arc<Notify>,
) -> Option<Sink> {
    loop {
        let text = tokio::select! {
            biased;
            _ = end.notified() => return Some(sink),
            text = queue.recv() => text?,
        };
        let size = text.len();
        let write = sink.send(Frame::Text(text.into()));
        let written = tokio::time::timeout(WRITE_LIMIT, write).await;
        client.sent(size);
        if !matches!(written, Ok(Ok(()))) {
            client.close.notify_one();
            // Senders must not wait for a queue that nobody empties.
            queue.close();
            return None;
        }
    }
}
