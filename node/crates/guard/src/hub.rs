//! The WebSocket connections to the nodes, which all clients share.
//!
//! Clients with the same subscription share one at the node. One table behind
//! one lock says who gets which events. Work that waits for a node happens
//! outside of that lock, one step at a time for each subscription.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering::Relaxed};
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::{Duration, Instant};

use futures_util::{SinkExt, StreamExt};
use serde_json::value::RawValue;
use serde_json::{json, Value};
use tokio::sync::{mpsc, oneshot, Notify};
use tokio_tungstenite::tungstenite::protocol::WebSocketConfig;
use tokio_tungstenite::tungstenite::Message as Frame;
use tokio_tungstenite::{MaybeTlsStream, WebSocketStream};
use tracing::{info, warn};

use crate::gojson;
use crate::message::{Call, Id, Message, RpcError};

const CONNECT_LIMIT: Duration = Duration::from_secs(10);
const RETRY: Duration = Duration::from_secs(5);
const ANSWER_LIMIT: Duration = Duration::from_secs(10);
const PING: Duration = Duration::from_secs(10);
/// Without any sign of the node for this long, the connection is dead.
const SILENCE: Duration = Duration::from_secs(30);
const MIGRATE: Duration = Duration::from_secs(2);
const MAX_UPSTREAM_MESSAGE: usize = 16 << 20;
/// Messages on their way to a node.
const OUTGOING: usize = 256;
/// What may wait for a slow client.
const QUEUE: usize = 64;
const QUEUE_BYTES: usize = 2 * MAX_UPSTREAM_MESSAGE;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Dialect {
    /// `subscribe` of CometBFT. Events have the ID of the request.
    Comet,
    /// `eth_subscribe`. The node chooses an ID for the events.
    Eth,
}

/// The queue of one client.
pub struct Client {
    id: u64,
    queue: mpsc::Sender<String>,
    waiting: AtomicUsize,
    /// Woken when the connection has to end.
    pub close: Notify,
}

impl Client {
    pub fn new() -> (Arc<Self>, mpsc::Receiver<String>) {
        static NEXT: AtomicU64 = AtomicU64::new(0);
        let (queue, receive) = mpsc::channel(QUEUE);
        let client = Self {
            id: NEXT.fetch_add(1, Relaxed),
            queue,
            waiting: AtomicUsize::new(0),
            close: Notify::new(),
        };
        (Arc::new(client), receive)
    }

    /// Queues an answer, and waits when the queue is full.
    pub async fn send(&self, text: String) {
        self.waiting.fetch_add(text.len(), Relaxed);
        // An error means that the connection ended.
        let _ = self.queue.send(text).await;
    }

    /// Queues an event. A client that is too slow is closed.
    fn push(&self, text: String) {
        let size = text.len();
        let before = self.waiting.fetch_add(size, Relaxed);
        let fits = before == 0 || before + size <= QUEUE_BYTES;
        if !fits || self.queue.try_send(text).is_err() {
            self.close.notify_one();
        }
    }

    /// A queued message was written.
    pub fn sent(&self, size: usize) {
        self.waiting.fetch_sub(size, Relaxed);
    }
}

/// Why a subscription request failed.
#[derive(Clone, Debug)]
pub enum Failure {
    /// The error of the node, for the client.
    Node(RpcError),
    Limit {
        scope: &'static str,
        limit: usize,
    },
    Text(String),
}

impl Failure {
    fn text(text: &str) -> Self {
        Self::Text(text.into())
    }

    pub fn message(self) -> Message {
        match self {
            Self::Node(error) => Message {
                version: "2.0".into(),
                error: Some(error),
                ..Message::default()
            },
            Self::Limit { scope, limit } => Message::failure(
                (-32005, "WebSocket resource exhausted"),
                json!({"scope": scope, "limit": limit}),
            ),
            Self::Text(text) => Message::failure((-100, &text), Value::Null),
        }
    }
}

type Outcome<T> = Result<T, Failure>;

const UNKNOWN: &str = "subscription does not exist";

pub struct Hub {
    dialect: Dialect,
    /// `ws://host:port/path` for each connection.
    targets: Vec<String>,
    per_client: usize,
    per_connection: usize,
    next: AtomicU64,
    table: Mutex<Table>,
}

#[derive(Default)]
struct Table {
    links: Vec<Link>,
    /// By key, see `key`.
    subscriptions: HashMap<Arc<str>, Subscription>,
    handles: HashMap<String, Arc<str>>,
    /// The connection and the ID that events have there.
    wires: HashMap<(usize, String), Arc<str>>,
    clients: HashMap<u64, HashSet<Arc<str>>>,
    /// Only one task at a time asks a node about a subscription.
    gates: HashMap<Arc<str>, Arc<tokio::sync::Mutex<()>>>,
}

/// One connection to a node.
#[derive(Default)]
struct Link {
    /// `None` while there is no connection.
    outgoing: Option<mpsc::Sender<String>>,
    /// Counts connections, so that late work can see that it is late.
    round: u64,
    waiting: HashMap<String, Waiting>,
}

enum Waiting {
    Request(oneshot::Sender<Message>),
    /// The answer decides about this subscription.
    Subscribe(Arc<str>, oneshot::Sender<Message>),
    /// Nobody waits for this subscription anymore. If it starts, it is
    /// stopped.
    Abandoned,
}

struct Subscription {
    /// What `eth_subscribe` answers. It stays when the node changes.
    handle: String,
    link: usize,
    /// The ID of its events at the node, once it runs there.
    wire: Option<String>,
    /// The result of the node, for clients that join.
    ack: Box<RawValue>,
    members: HashMap<u64, Member>,
}

struct Member {
    client: Arc<Client>,
    call: Arc<Call>,
    /// Events that came before the answer, which has to be first.
    held: Option<Vec<String>>,
}

impl Member {
    fn event(&mut self, text: String) {
        match &mut self.held {
            None => self.client.push(text),
            Some(held) if held.len() < QUEUE => held.push(text),
            Some(_) => self.client.close.notify_one(),
        }
    }

    /// Sends the answer, and then the events that came before it.
    fn accept(&mut self, answer: &Message) {
        if let Some(held) = self.held.take() {
            if let Some(id) = &self.call.message.id {
                self.client.push(answer.text(Some(id)));
            }
            held.into_iter().for_each(|text| self.client.push(text));
        }
    }
}

impl Hub {
    pub fn new(
        dialect: Dialect,
        targets: Vec<String>,
        per_client: usize,
        per_connection: usize,
    ) -> Arc<Self> {
        let mut table = Table::default();
        table.links.resize_with(targets.len(), Link::default);
        Arc::new(Self {
            dialect,
            targets,
            per_client,
            per_connection,
            next: AtomicU64::new(1),
            table: Mutex::new(table),
        })
    }

    /// Connects to the nodes. Needs a running Tokio runtime.
    pub fn start(self: &Arc<Self>) {
        for link in 0..self.targets.len() {
            tokio::spawn(self.clone().run(link));
        }
        let hub = self.clone();
        tokio::spawn(async move {
            loop {
                tokio::time::sleep(MIGRATE).await;
                hub.migrate().await;
            }
        });
    }

    fn table(&self) -> MutexGuard<'_, Table> {
        self.table.lock().unwrap()
    }

    // ---- Connections ----

    async fn run(self: Arc<Self>, link: usize) {
        let target = &self.targets[link];
        loop {
            // There are many connections, and most of them are quiet.
            let config = WebSocketConfig::default()
                .read_buffer_size(8 << 10)
                .max_message_size(Some(MAX_UPSTREAM_MESSAGE))
                .max_frame_size(Some(MAX_UPSTREAM_MESSAGE));
            let connect = tokio_tungstenite::connect_async_with_config(
                target.as_str(),
                Some(config),
                true,
            );
            let started = Instant::now();
            match tokio::time::timeout(CONNECT_LIMIT, connect).await {
                Ok(Ok((socket, _))) => {
                    info!(target, "upstream websocket connected");
                    self.serve(link, socket).await;
                    warn!(target, "upstream websocket closed");
                }
                Ok(Err(error)) => {
                    warn!(target, %error, "error connecting");
                }
                Err(_) => warn!(target, "timeout while connecting"),
            }
            // A connection that worked for a while is replaced at once.
            tokio::time::sleep(RETRY.saturating_sub(started.elapsed())).await;
        }
    }

    async fn serve(
        self: &Arc<Self>,
        link: usize,
        mut socket: WebSocketStream<MaybeTlsStream<tokio::net::TcpStream>>,
    ) {
        let (outgoing, mut queue) = mpsc::channel(OUTGOING);
        let round = {
            let link = &mut self.table().links[link];
            link.outgoing = Some(outgoing);
            link.round += 1;
            link.round
        };
        let hub = self.clone();
        let restore = tokio::spawn(async move {
            hub.restore(link, round).await;
        });
        let mut ping = tokio::time::interval(PING);
        let mut heard = Instant::now();
        loop {
            let write = tokio::select! {
                frame = socket.next() => {
                    heard = Instant::now();
                    match frame {
                        Some(Ok(Frame::Text(text))) => {
                            self.receive(link, text.as_str());
                            continue;
                        }
                        Some(Ok(Frame::Binary(bytes))) => {
                            let text = String::from_utf8_lossy(&bytes);
                            self.receive(link, &text);
                            continue;
                        }
                        // The answer to a ping waits to be written.
                        Some(Ok(Frame::Ping(_))) => None,
                        Some(Ok(Frame::Pong(_) | Frame::Frame(_))) => continue,
                        Some(Ok(Frame::Close(_)) | Err(_)) | None => break,
                    }
                }
                text = queue.recv() => match text {
                    Some(text) => Some(Frame::Text(text.into())),
                    // The connection was given up.
                    None => break,
                },
                _ = ping.tick() => {
                    if heard.elapsed() > SILENCE {
                        break;
                    }
                    Some(Frame::Ping(Default::default()))
                }
            };
            let write = async {
                match write {
                    Some(frame) => socket.send(frame).await,
                    None => socket.flush().await,
                }
            };
            let written = tokio::time::timeout(ANSWER_LIMIT, write).await;
            if !matches!(written, Ok(Ok(()))) {
                break;
            }
        }
        restore.abort();
        let table = &mut *self.table();
        table.links[link].outgoing = None;
        // Who waits for an answer hears that there will be none.
        table.links[link].waiting.clear();
        table.wires.retain(|(at, _), _| *at != link);
        for subscription in table.subscriptions.values_mut() {
            if subscription.link == link {
                subscription.wire = None;
            }
        }
    }

    /// Subscribes again after a connection was lost.
    async fn restore(&self, link: usize, round: u64) {
        let keys: Vec<Arc<str>> = {
            let table = self.table();
            let here = table.subscriptions.iter();
            let here = here.filter(|(_, s)| s.link == link);
            here.map(|(key, _)| key.clone()).collect()
        };
        for key in keys {
            let _gate = self.gate(&key).await;
            let lost = self
                .table()
                .subscriptions
                .get(&key)
                .is_some_and(|s| s.link == link && s.wire.is_none());
            if !lost {
                continue;
            }
            if let Err(error) = self.start_at(link, &key).await {
                warn!(key = &*key, ?error, "error re-submitting subscriptions");
                let link = &mut self.table().links[link];
                if link.round == round {
                    link.outgoing = None;
                }
                return;
            }
        }
    }

    /// Moves subscriptions away from connections that are down.
    async fn migrate(&self) {
        let keys: Vec<Arc<str>> = {
            let table = self.table();
            if table.links.iter().all(|l| l.outgoing.is_none()) {
                return;
            }
            let down = |s: &Subscription| {
                s.wire.is_none() && table.links[s.link].outgoing.is_none()
            };
            let lost = table.subscriptions.iter().filter(|(_, s)| down(s));
            lost.map(|(key, _)| key.clone()).collect()
        };
        for key in keys {
            let _gate = self.gate(&key).await;
            let new = {
                let mut table = self.table();
                let Ok(new) = self.choose(&table) else {
                    return;
                };
                let down = |s: &Subscription| {
                    s.wire.is_none() && table.links[s.link].outgoing.is_none()
                };
                if !table.subscriptions.get(&key).is_some_and(down) {
                    continue;
                }
                if let Some(s) = table.subscriptions.get_mut(&key) {
                    s.link = new;
                }
                new
            };
            match self.start_at(new, &key).await {
                Ok(()) => info!(
                    key = &*key,
                    "ws subscription migrated to healthy upstream"
                ),
                // The next connection there tries it again.
                Err(error) => {
                    warn!(key = &*key, ?error, "ws subscription migration");
                    self.table().links[new].outgoing = None;
                }
            }
        }
    }

    /// The connection with the fewest subscriptions, each in turn when they
    /// have the same number.
    fn choose(&self, table: &Table) -> Outcome<usize> {
        let count = table.links.len();
        let first = self.next.fetch_add(1, Relaxed) as usize;
        let best = (0..count)
            .map(|i| (first + i) % count)
            .filter(|i| table.links[*i].outgoing.is_some())
            .map(|i| (table.load(i), i))
            .min_by_key(|(load, _)| *load);
        match best {
            None => Err(Failure::text(
                "ws upstream pool: no healthy connection available",
            )),
            Some((load, _)) if load >= self.per_connection => {
                Err(Failure::Limit {
                    scope: "upstream_connection",
                    limit: self.per_connection,
                })
            }
            Some((_, i)) => Ok(i),
        }
    }

    // ---- Requests ----

    /// Asks any node. `None`: there is no answer.
    pub async fn request(&self, message: &Message) -> Option<Message> {
        let link = {
            let table = self.table();
            let count = table.links.len();
            let first = self.next.fetch_add(1, Relaxed) as usize;
            (0..count)
                .map(|i| (first + i) % count)
                .filter(|i| table.links[*i].outgoing.is_some())
                .min_by_key(|i| table.load(*i))?
        };
        self.ask(link, message, None).await
    }

    fn request_id(&self) -> String {
        let number = self.next.fetch_add(1, Relaxed);
        match self.dialect {
            Dialect::Comet => format!("cosmoguard-request-{number}"),
            Dialect::Eth => number.to_string(),
        }
    }

    /// The node takes only numbers as the ID of `eth_subscribe`.
    fn wire_id(&self, id: &str) -> Id {
        match (self.dialect, id.parse()) {
            (Dialect::Eth, Ok(number)) => Id::Number(number),
            _ => Id::Text(id.into()),
        }
    }

    /// `subscription`: the key and the ID, if the message starts one.
    async fn ask(
        &self,
        link: usize,
        message: &Message,
        subscription: Option<(Arc<str>, String)>,
    ) -> Option<Message> {
        let (send, receive) = oneshot::channel();
        let (id, waiting) = match subscription {
            Some((key, id)) => (id, Waiting::Subscribe(key, send)),
            None => (self.request_id(), Waiting::Request(send)),
        };
        let text = message.text(Some(&self.wire_id(&id)));
        let subscribes = matches!(waiting, Waiting::Subscribe(..));
        let (outgoing, round) = {
            let link = &mut self.table().links[link];
            let outgoing = link.outgoing.clone()?;
            link.waiting.insert(id.clone(), waiting);
            (outgoing, link.round)
        };
        /// Forgets the request when the client leaves or the time is over.
        struct Forget<'a> {
            hub: &'a Hub,
            link: usize,
            round: u64,
            id: String,
            subscribes: bool,
        }
        impl Drop for Forget<'_> {
            fn drop(&mut self) {
                let link = &mut self.hub.table().links[self.link];
                if link.round != self.round {
                    return;
                }
                if let Some(waiting) = link.waiting.get_mut(&self.id) {
                    if self.subscribes {
                        *waiting = Waiting::Abandoned;
                    } else {
                        link.waiting.remove(&self.id);
                    }
                }
            }
        }
        let _forget = Forget {
            hub: self,
            link,
            round,
            id,
            subscribes,
        };
        let answer = async {
            outgoing.send(text).await.ok()?;
            receive.await.ok()
        };
        tokio::time::timeout(ANSWER_LIMIT, answer).await.ok()?
    }

    // ---- Messages of the nodes ----

    fn receive(&self, link: usize, text: &str) {
        let Ok(message) = Message::read(text) else {
            warn!(link, "bad message from upstream");
            return;
        };
        let table = &mut *self.table();
        if let (None, Some(params)) = (&message.id, &message.params) {
            table.eth_event(link, &message, params);
            return;
        }
        let id = match &message.id {
            Some(Id::Text(id)) => id.to_string(),
            Some(Id::Number(id)) => id.to_string(),
            _ => {
                warn!(link, "dropped message from upstream with no ID");
                return;
            }
        };
        let wire = (link, id);
        let key = match self.dialect {
            Dialect::Comet => table.wires.get(&wire).cloned(),
            Dialect::Eth => None,
        };
        let is_event = message.error.is_none()
            && message.result.as_ref().is_some_and(|r| is_comet_event(r));
        if let Some(key) = key.as_ref().filter(|_| is_event) {
            table.comet_event(key, &message);
            return;
        }
        match table.links[link].waiting.remove(&wire.1) {
            Some(Waiting::Request(send)) => {
                // The client may be gone.
                let _ = send.send(message);
            }
            Some(Waiting::Subscribe(key, send)) => {
                // Before the next message is read, which may be an event.
                self.started(table, link, &key, &message);
                let _ = send.send(message);
            }
            Some(Waiting::Abandoned) => {
                let wire = match self.dialect {
                    Dialect::Comet => return,
                    Dialect::Eth => message.result.as_ref().and_then(|r| {
                        serde_json::from_str::<String>(r.get()).ok()
                    }),
                };
                if let (Some(wire), Some(outgoing)) =
                    (wire, &table.links[link].outgoing)
                {
                    let stop = request("eth_unsubscribe", json!([wire]));
                    let id = self.wire_id(&self.request_id());
                    // If this fails, its events go nowhere.
                    let _ = outgoing.try_send(stop.text(Some(&id)));
                }
            }
            None => match key {
                // Such as the news that the node ended the subscription.
                Some(key) if message.error.is_some() => {
                    table.comet_event(&key, &message);
                }
                _ => warn!(link, "dropped message from upstream"),
            },
        }
    }

    /// Reads the answer to a subscription that a node starts.
    fn started(
        &self,
        table: &mut Table,
        link: usize,
        key: &Arc<str>,
        message: &Message,
    ) {
        let Some(wire) = self.accepted(message) else {
            return;
        };
        let Some(subscription) = table.subscriptions.get_mut(key) else {
            return;
        };
        if let (Dialect::Eth, Some(wire)) = (self.dialect, wire) {
            table.wires.insert((link, wire.clone()), key.clone());
            subscription.wire = Some(wire);
        } else {
            subscription.wire = Some(subscription.handle.clone());
        }
        if let (Dialect::Comet, Some(result)) = (self.dialect, &message.result) {
            subscription.ack = result.clone();
        }
        let answer = subscription.answer(self.dialect);
        let members = subscription.members.values_mut();
        members.for_each(|member| member.accept(&answer));
    }

    /// `None` if the node did not start the subscription. Otherwise the ID of
    /// its events, if the node chose one.
    fn accepted(&self, message: &Message) -> Option<Option<String>> {
        let result = message.result.as_ref()?.get();
        if message.error.is_some() {
            return None;
        }
        match self.dialect {
            Dialect::Comet => result.starts_with('{').then_some(None),
            Dialect::Eth => serde_json::from_str(result).ok().map(Some),
        }
    }

    // ---- Subscriptions ----

    async fn gate(&self, key: &Arc<str>) -> tokio::sync::OwnedMutexGuard<()> {
        let gate = {
            let mut table = self.table();
            // Those that nobody holds or waits for.
            if table.gates.len() > 2 * table.subscriptions.len() + 64 {
                table.gates.retain(|_, gate| Arc::strong_count(gate) > 1);
            }
            table.gates.entry(key.clone()).or_default().clone()
        };
        gate.lock_owned().await
    }

    /// Handles all methods about subscriptions. The answer to a client that
    /// subscribes is already in its queue then, before any event.
    pub async fn subscription(
        &self,
        client: &Arc<Client>,
        call: &Arc<Call>,
    ) -> Option<Message> {
        let done = match call.method() {
            "subscribe" | "eth_subscribe" => {
                return self.subscribe(client, call).await.err().map(|error| {
                    self.table().leave_failed(client.id);
                    error.message()
                });
            }
            "unsubscribe_all" => {
                self.leave(client).await;
                Ok("{}")
            }
            method => self.unsubscribe(client, call).await.map(|()| {
                if method == "eth_unsubscribe" {
                    "true"
                } else {
                    "{}"
                }
            }),
        };
        Some(match done {
            Ok(result) => Message::success(result.into()),
            Err(error) => error.message(),
        })
    }

    async fn subscribe(
        &self,
        client: &Arc<Client>,
        call: &Arc<Call>,
    ) -> Outcome<()> {
        let key: Arc<str> = key(call)?.into();
        let _gate = self.gate(&key).await;
        let member = Member {
            client: client.clone(),
            call: call.clone(),
            held: Some(Vec::new()),
        };
        let link = {
            let table = &mut *self.table();
            let joined = table.clients.get(&client.id);
            let already = joined.is_some_and(|keys| keys.contains(&key));
            let count = joined.map_or(0, HashSet::len);
            if !already && count >= self.per_client {
                return Err(Failure::Limit {
                    scope: "client",
                    limit: self.per_client,
                });
            }
            if let Some(subscription) = table.subscriptions.get_mut(&key) {
                let answer = subscription.answer(self.dialect);
                let mut member = member;
                member.accept(&answer);
                // Again with another ID: events have the new one from now on.
                if !already || call.message.id.is_some() {
                    subscription.members.insert(client.id, member);
                }
                table.clients.entry(client.id).or_default().insert(key);
                return Ok(());
            }
            let link = self.choose(table)?;
            let number = new_handle();
            let handle = match self.dialect {
                Dialect::Comet => number,
                Dialect::Eth => {
                    let hex = |b: u8| format!("{b:02x}");
                    let id = format!("cg:{number}");
                    format!("0x{}", id.bytes().map(hex).collect::<String>())
                }
            };
            table.handles.insert(handle.clone(), key.clone());
            let subscription = Subscription {
                handle,
                link,
                wire: None,
                ack: raw("{}"),
                members: HashMap::from([(client.id, member)]),
            };
            table.subscriptions.insert(key.clone(), subscription);
            table
                .clients
                .entry(client.id)
                .or_default()
                .insert(key.clone());
            link
        };
        /// Also when the client leaves before the node answers.
        struct Undo<'a> {
            hub: &'a Hub,
            key: &'a Arc<str>,
            started: bool,
        }
        impl Drop for Undo<'_> {
            fn drop(&mut self) {
                if !self.started {
                    self.hub.table().remove(self.key);
                }
            }
        }
        let mut undo = Undo {
            hub: self,
            key: &key,
            started: false,
        };
        let started = self.start_at(link, &key).await;
        undo.started = started.is_ok();
        started
    }

    /// Starts a subscription of the table at a node.
    async fn start_at(&self, link: usize, key: &Arc<str>) -> Outcome<()> {
        let id = {
            let table = &mut *self.table();
            let Some(subscription) = table.subscriptions.get(key) else {
                return Ok(());
            };
            match self.dialect {
                Dialect::Eth => self.request_id(),
                // Known before the node answers, as events may be faster.
                Dialect::Comet => {
                    let handle = subscription.handle.clone();
                    table.wires.insert((link, handle.clone()), key.clone());
                    handle
                }
            }
        };
        let message = Message {
            version: "2.0".into(),
            method: match self.dialect {
                Dialect::Comet => "subscribe".into(),
                Dialect::Eth => "eth_subscribe".into(),
            },
            params: Some(params(key)),
            ..Message::default()
        };
        let name = message.method.clone();
        let answer = self.ask(link, &message, Some((key.clone(), id))).await;
        match answer {
            None => {
                // The node may have started it.
                if self.dialect == Dialect::Comet {
                    let stop = Message {
                        method: "unsubscribe".into(),
                        ..message
                    };
                    let id = self.wire_id(&self.request_id());
                    let table = self.table();
                    if let Some(outgoing) = &table.links[link].outgoing {
                        let _ = outgoing.try_send(stop.text(Some(&id)));
                    }
                }
                Err(Failure::Text(format!("no answer to {name}")))
            }
            Some(Message {
                error: Some(error), ..
            }) => Err(Failure::Node(error)),
            Some(answer) if self.accepted(&answer).is_none() => {
                Err(Failure::Text(format!(
                    "upstream {name} returned a missing result"
                )))
            }
            Some(_) => Ok(()),
        }
    }

    async fn unsubscribe(
        &self,
        client: &Arc<Client>,
        call: &Arc<Call>,
    ) -> Outcome<()> {
        let mut key: Arc<str> = key(call)?.into();
        if key.starts_with("0x") {
            let table = self.table();
            let known = table.handles.get(&*key).cloned();
            key = known.ok_or_else(|| Failure::text(UNKNOWN))?;
        }
        let _gate = self.gate(&key).await;
        let (link, member) = {
            let table = &mut *self.table();
            let member = table
                .part(client.id, &key)
                .ok_or_else(|| Failure::text(UNKNOWN))?;
            match table.subscriptions.get(&key) {
                Some(s) if s.members.is_empty() => (s.link, member),
                _ => return Ok(()),
            }
        };
        let stopped = self.stop_at(link, &key).await;
        let table = &mut *self.table();
        if let Err(Failure::Node(_)) = &stopped {
            // The node goes on with it, so the client keeps it.
            if let Some(s) = table.subscriptions.get_mut(&key) {
                s.members.insert(client.id, member);
                table.clients.entry(client.id).or_default().insert(key);
                return stopped;
            }
        }
        table.remove(&key);
        stopped
    }

    /// Stops a subscription at a node. The caller removes it from the table.
    async fn stop_at(&self, link: usize, key: &Arc<str>) -> Outcome<()> {
        let wire = match self.table().subscriptions.get(key) {
            Some(Subscription {
                wire: Some(wire), ..
            }) => wire.clone(),
            // It does not run now.
            _ => return Ok(()),
        };
        let message = match self.dialect {
            Dialect::Comet => Message {
                version: "2.0".into(),
                method: "unsubscribe".into(),
                params: Some(params(key)),
                ..Message::default()
            },
            Dialect::Eth => request("eth_unsubscribe", json!([wire])),
        };
        match self.ask(link, &message, None).await {
            None => {
                Err(Failure::Text(format!("no answer to {}", message.method)))
            }
            Some(Message {
                error: Some(error), ..
            }) => Err(Failure::Node(error)),
            Some(_) => Ok(()),
        }
    }

    /// Ends all subscriptions of a client.
    pub async fn leave(&self, client: &Arc<Client>) {
        let keys = self.table().clients.get(&client.id).cloned();
        for key in keys.into_iter().flatten() {
            self.drop_member(client.id, &key).await;
        }
    }

    async fn drop_member(&self, client: u64, key: &Arc<str>) {
        let _gate = self.gate(key).await;
        let link = {
            let table = &mut *self.table();
            table.part(client, key);
            match table.subscriptions.get(key) {
                Some(s) if s.members.is_empty() => s.link,
                _ => return,
            }
        };
        if let Err(error) = self.stop_at(link, key).await {
            warn!(key = &**key, ?error, "error unsubscribing");
        }
        self.table().remove(key);
    }

    /// Ends the subscriptions that new rules do not allow.
    pub async fn revoke(&self, allowed: impl Fn(&Call) -> bool) {
        let mut denied = Vec::new();
        for (key, subscription) in &self.table().subscriptions {
            for (client, member) in &subscription.members {
                if !allowed(&member.call) {
                    denied.push((*client, key.clone(), member.client.clone()));
                }
            }
        }
        for (id, key, client) in denied {
            warn!(key = &*key, "subscription revoked by rule reload");
            if self.dialect == Dialect::Eth {
                // This protocol has no message for it.
                client.close.notify_one();
                continue;
            }
            let call = {
                let table = self.table();
                let member = table
                    .subscriptions
                    .get(&key)
                    .and_then(|s| s.members.get(&id));
                member.map(|m| m.call.clone())
            };
            self.drop_member(id, &key).await;
            let Some(id) = call.and_then(|c| c.message.id.clone()) else {
                continue;
            };
            let notice = Message::failure(
                (-32000, "Server error"),
                "subscription was canceled (reason: denied by policy)".into(),
            );
            client.push(notice.text(Some(&id)));
        }
    }
}

impl Subscription {
    /// The answer for a client that subscribes.
    fn answer(&self, dialect: Dialect) -> Message {
        Message::success(match dialect {
            Dialect::Comet => self.ack.get().to_string(),
            Dialect::Eth => format!("\"{}\"", self.handle),
        })
    }
}

impl Table {
    fn load(&self, link: usize) -> usize {
        // shortcut: counts each time, which is fine for the hundreds of
        // subscriptions that the limits allow.
        self.subscriptions
            .values()
            .filter(|s| s.link == link)
            .count()
    }

    /// Takes a client out of a subscription, which stays.
    fn part(&mut self, client: u64, key: &Arc<str>) -> Option<Member> {
        if let Some(keys) = self.clients.get_mut(&client) {
            keys.remove(key);
            if keys.is_empty() {
                self.clients.remove(&client);
            }
        }
        self.subscriptions.get_mut(key)?.members.remove(&client)
    }

    /// Forgets the client if it has no subscriptions.
    fn leave_failed(&mut self, client: u64) {
        if self.clients.get(&client).is_some_and(HashSet::is_empty) {
            self.clients.remove(&client);
        }
    }

    fn remove(&mut self, key: &Arc<str>) {
        let Some(old) = self.subscriptions.remove(key) else {
            return;
        };
        self.handles.remove(&old.handle);
        self.wires.remove(&(old.link, old.handle));
        if let Some(wire) = old.wire {
            self.wires.remove(&(old.link, wire));
        }
        for client in old.members.keys() {
            if let Some(keys) = self.clients.get_mut(client) {
                keys.remove(key);
            }
            self.leave_failed(*client);
        }
    }

    fn comet_event(&mut self, key: &Arc<str>, message: &Message) {
        let Some(subscription) = self.subscriptions.get_mut(key) else {
            return;
        };
        for member in subscription.members.values_mut() {
            member.event(message.text(member.call.message.id.as_ref()));
        }
    }

    fn eth_event(&mut self, link: usize, message: &Message, params: &RawValue) {
        type Fields = BTreeMap<String, Box<RawValue>>;
        let event = || {
            let mut fields: Fields = serde_json::from_str(params.get()).ok()?;
            let wire = fields.get("subscription")?.get();
            let wire: String = serde_json::from_str(wire).ok()?;
            let key = self.wires.get(&(link, wire))?;
            let handle = &self.subscriptions.get(key)?.handle;
            fields.insert("subscription".into(), raw(&format!("\"{handle}\"")));
            let message = Message {
                version: message.version.clone(),
                method: message.method.clone(),
                params: serde_json::value::to_raw_value(&fields).ok(),
                ..Message::default()
            };
            Some((key.clone(), message.text(None)))
        };
        let Some((key, text)) = event() else {
            warn!(link, "dropped event of an unknown subscription");
            return;
        };
        if let Some(subscription) = self.subscriptions.get_mut(&key) {
            for member in subscription.members.values_mut() {
                member.event(text.clone());
            }
        }
    }
}

/// Whether a result is an event and not the answer to `subscribe`.
fn is_comet_event(result: &RawValue) -> bool {
    type Fields<'a> = HashMap<std::borrow::Cow<'a, str>, &'a RawValue>;
    serde_json::from_str::<Fields>(result.get()).is_ok_and(|fields| {
        ["height", "data", "events"]
            .iter()
            .any(|f| fields.contains_key(*f))
    })
}

/// Random, since one client must not know the subscriptions of another.
fn new_handle() -> String {
    use std::hash::{BuildHasher, RandomState};
    (RandomState::new().hash_one(Instant::now()) >> 1).to_string()
}

fn raw(json: &str) -> Box<RawValue> {
    RawValue::from_string(json.into()).expect("the caller writes valid JSON")
}

fn request(method: &str, params: Value) -> Message {
    Message {
        version: "2.0".into(),
        method: method.into(),
        params: Some(raw(&params.to_string())),
        ..Message::default()
    }
}

/// Subscriptions with the same key are the same. It is the query, or JSON for
/// params that are more than a query.
fn key(call: &Call) -> Outcome<String> {
    let bad = || Failure::text("bad params for subscribe");
    let eth = call.method() == "eth_subscribe";
    match &call.params {
        Value::Object(_) if eth => Err(bad()),
        Value::Object(params) => {
            let mut params = params.clone();
            params.retain(|name, value| match name.as_str() {
                "query" | "filter" => !value.is_null(),
                "slim" => !matches!(value, Value::Null | Value::Bool(false)),
                _ => true,
            });
            let query = params.get("query").and_then(Value::as_str);
            match (query, params.get("filter")) {
                (None, None) => return Err(bad()),
                (Some(query), None) if params.len() == 1 => {
                    return Ok(query_key(query));
                }
                (_, Some(filter)) => {
                    let filter = crate::filter::canonical(filter);
                    params.insert("filter".into(), filter);
                }
                _ => {}
            }
            Ok(gojson::to_string(&Value::Object(params)))
        }
        Value::Array(params) => match params.first() {
            None => Err(Failure::text("missing subscription param")),
            Some(Value::String(query)) => Ok(match call.method() {
                "subscribe" | "unsubscribe" => query_key(query),
                "eth_subscribe"
                    if params.len() > 1 || query.starts_with('[') =>
                {
                    gojson::to_string(&call.params)
                }
                _ => query.clone(),
            }),
            Some(_) => Err(Failure::text("bad query format (should be string)")),
        },
        _ => Err(bad()),
    }
}

/// A query that looks like JSON is put into a list, so that it stays a query.
fn query_key(query: &str) -> String {
    match query.starts_with(['{', '[']) {
        true => gojson::to_string(&json!([query])),
        false => query.to_string(),
    }
}

/// The params that a key stands for.
fn params(key: &str) -> Box<RawValue> {
    match key.starts_with(['{', '[']) {
        true => RawValue::from_string(key.into()).ok(),
        false => None,
    }
    .unwrap_or_else(|| raw(&json!([key]).to_string()))
}
