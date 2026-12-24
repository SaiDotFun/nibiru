//! JSON-RPC over HTTP: `POST /` of the RPC and EVM RPC ports.

use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::time::{Duration, Instant};

use axum::body::Body;
use axum::response::Response;
use bytes::Bytes;
use hyper::header::{self, HeaderValue};
use hyper::StatusCode;
use prometheus::HistogramVec;
use serde_json::{json, Value};
use tracing::{info, warn};

use crate::admission::{age, allows_everyone, stale_window, storable};
use crate::cache::{Fresh, Front, Got, Key, Put, Share, State};
use crate::config::Action;
use crate::cors::add_vary_origin;
use crate::http::{
    cooldown_headers, empty, error, plain, seconds_up, set_state, stream,
    Cached, Exchange, Shared, COOLDOWN, NO_UPSTREAM,
};
use crate::message::{
    execution_timed_out, timed_out, wanted_with_status, Bad, Call, Id, Message,
    Parsed, INVALID, PARSE_ERROR, RATE_LIMITED, UNAUTHORIZED, UPSTREAM_ERROR,
};
use crate::rules::{CachePolicy, CallMatch, Rule, Rules, Section};
use crate::upstream::{Broken, Fetched, Pool, Whole};

pub const COOLDOWN_CODE: i64 = -32002;

/// An answer in the cache, for calls over HTTP and over WebSockets.
pub struct Answer {
    pub message: Message,
    /// The white space after it, such as the line end that the node writes.
    suffix: String,
    /// The upstream lets pages of every origin read it.
    everyone: bool,
}

impl Answer {
    pub fn put(message: Message, stale: Duration) -> Put<Cached> {
        Self {
            message,
            suffix: String::new(),
            everyone: false,
        }
        .into_put(stale)
    }

    fn into_put(self, stale: Duration) -> Put<Cached> {
        Put {
            cost: self.message.size() + self.suffix.len(),
            stale,
            value: Cached::Call(Arc::new(self)),
        }
    }
}

pub struct CallProxy {
    name: &'static str,
    shared: Arc<Shared>,
    pool: Arc<Pool>,
    section: fn(&Rules) -> &Section<CallMatch>,
    durations: HistogramVec,
    batches: HistogramVec,
    front: Arc<Front<Arc<Fetched>, Cached>>,
}

/// The labels of the histogram for single calls.
pub const LABELS: [&str; 5] =
    ["method", "cache", "action", "rule_id", "upstream"];

/// The name of a method in metrics.
pub fn label<'a>(rule: Option<&'a Rule<CallMatch>>, call: &Call) -> &'a str {
    rule.and_then(|r| r.matches.methods.label(call.method()))
        .map_or("other", |label| label)
}

/// The rule for a call, and what happens to it.
pub fn find<'a>(
    section: &'a Section<CallMatch>,
    call: &Call,
) -> (Option<&'a Rule<CallMatch>>, Action) {
    let rule = section
        .rules
        .iter()
        .find(|r| r.matches.matches(call.method(), || &call.params));
    (rule, rule.map_or(section.default, |r| r.action))
}

fn json_answer(status: StatusCode, text: String) -> Response {
    let mut response = Response::new(Body::from(text));
    *response.status_mut() = status;
    let json = HeaderValue::from_static("application/json");
    response.headers_mut().insert(header::CONTENT_TYPE, json);
    response
}

pub fn failure(error: (i64, &str), id: Option<&Id>) -> String {
    Message::failure(error, Value::Null).text(id)
}

/// The part of a call's outcome that differs between answers.
struct Outcome<'a> {
    cache: &'a str,
    action: Action,
    text: &'a str,
}

const ALLOWED: Outcome<'static> = Outcome {
    cache: "miss",
    action: Action::Allow,
    text: "allowed",
};

impl CallProxy {
    pub fn new(
        name: &'static str,
        shared: Arc<Shared>,
        pool: Arc<Pool>,
        section: fn(&Rules) -> &Section<CallMatch>,
    ) -> Self {
        let batch = format!("{name}_batch");
        Self {
            name,
            section,
            durations: shared.metrics.durations(name, &LABELS),
            batches: shared.metrics.durations(&batch, &["size_class"]),
            front: Front::new(shared.store.clone()),
            shared,
            pool,
        }
    }

    pub async fn answer(
        &self,
        exchange: Exchange,
        body: Bytes,
        rules: &Rules,
    ) -> Response {
        let invalid = |id: Option<Id>| match id {
            Some(id) => json_answer(StatusCode::OK, failure(INVALID, Some(&id))),
            None => empty(StatusCode::OK),
        };
        let calls = match Parsed::read(&String::from_utf8_lossy(&body)) {
            Err(Bad::Json) => {
                let text = failure(PARSE_ERROR, Some(&Id::Null));
                return json_answer(StatusCode::OK, text);
            }
            Err(Bad::Message) => return invalid(Some(Id::Null)),
            Ok(Parsed::One(message)) => {
                return match Call::new(message) {
                    Ok(call) => self.single(exchange, body, call, rules).await,
                    Err(id) => invalid(id),
                };
            }
            Ok(Parsed::Many(calls)) => calls,
        };
        if calls.is_empty() {
            return invalid(Some(Id::Null));
        }
        if calls.len() > rules.max_batch {
            warn!(
                handler = self.name,
                batch_size = calls.len(),
                max_batch_size = rules.max_batch,
                source = %exchange.source,
                "jsonrpc batch exceeds maxBatchSize",
            );
            return plain(
                StatusCode::PAYLOAD_TOO_LARGE,
                "jsonrpc batch size exceeds configured maximum",
            );
        }
        let mut seen = HashSet::new();
        let mut ids = calls.iter().flatten().filter_map(|c| c.id.as_ref());
        if !ids.all(|id| seen.insert(id)) {
            return invalid(Some(Id::Null));
        }
        self.batch(exchange, calls, rules).await
    }

    /// The key and the policy, if the answer may come from the cache.
    fn cacheable<'a>(
        &self,
        exchange: &Exchange,
        call: &Call,
        rule: Option<&'a Rule<CallMatch>>,
    ) -> Option<(Key, &'a CachePolicy)> {
        let rule = rule?;
        let policy = rule.cache.as_ref()?;
        if call.message.id.is_none() || call.subscribes() {
            return None;
        }
        let parts = call.key(rule.fingerprint, exchange.origin().is_some());
        Some((self.shared.store.key(self.name, parts), policy))
    }

    async fn single(
        &self,
        mut exchange: Exchange,
        body: Bytes,
        call: Call,
        rules: &Rules,
    ) -> Response {
        let (rule, action) = find((self.section)(rules), &call);
        if let Some(rule) = rule {
            exchange.rule = rule.id.clone();
        }
        let id = call.message.id.as_ref();
        let refuse = |status, error| match id {
            Some(id) => json_answer(status, failure(error, Some(id))),
            None => empty(StatusCode::OK),
        };
        let method = label(rule, &call);
        if let Some(Err(_)) = rule.map(|r| r.take(exchange.source)) {
            let outcome = Outcome {
                cache: "",
                action: Action::Deny,
                text: "denied (rate)",
            };
            self.record(&exchange, &call, method, outcome);
            return refuse(StatusCode::TOO_MANY_REQUESTS, RATE_LIMITED);
        }
        if action == Action::Deny {
            let outcome = Outcome {
                action,
                text: "denied",
                ..ALLOWED
            };
            self.record(&exchange, &call, method, outcome);
            return refuse(StatusCode::OK, UNAUTHORIZED);
        }
        if let Some((key, policy)) = self.cacheable(&exchange, &call, rule) {
            return self.cached(exchange, body, call, method, key, policy).await;
        }
        let forward = exchange.forward(body, false);
        let response = if id.is_some() {
            let reply = self.pool.send(&forward, &exchange.rule, None).await;
            exchange.upstream = reply.upstream.clone();
            stream(reply, None)
        } else {
            let limit = self.shared.fetch_limit(false);
            let fetched = self.pool.fetch(&forward, &exchange.rule, limit).await;
            exchange.upstream = fetched.upstream;
            empty(StatusCode::OK)
        };
        self.record(&exchange, &call, method, ALLOWED);
        response
    }

    async fn cached(
        &self,
        mut exchange: Exchange,
        body: Bytes,
        call: Call,
        method: &str,
        key: Key,
        policy: &CachePolicy,
    ) -> Response {
        let id = call.message.id.as_ref();
        let origin = exchange.origin().is_some();
        let fetch = |refresh| {
            let forward = exchange.forward(body.clone(), refresh);
            let (pool, policy) = (self.pool.clone(), policy.clone());
            let limit = self.shared.fetch_limit(refresh);
            let rule = exchange.rule.clone();
            let method = call.method().to_string();
            async move {
                let fetched = pool.fetch(&forward, &rule, limit).await;
                let mut late = fetched.timed_out;
                let share = match &fetched.answer {
                    Err(Broken::NoUpstream) => Share::No,
                    Err(_) => Share::Waiting,
                    Ok(whole) => match read(whole) {
                        Some(answer) => {
                            late |= timed_out(&method, &answer.message);
                            shareable(answer, whole, &policy, origin)
                        }
                        None => Share::No,
                    },
                };
                Fresh {
                    whole: Arc::new(fetched),
                    share,
                    timed_out: late,
                }
            }
        };
        let mut outcome = ALLOWED;
        let from_cache = |cached: &Cached, state: State| {
            let Cached::Call(answer) = cached else {
                // Its key has the name of another proxy.
                return empty(StatusCode::BAD_GATEWAY);
            };
            let text = answer.message.text(id) + &answer.suffix;
            let mut response = json_answer(StatusCode::OK, text);
            self.allow_origins(&mut response, &exchange, answer);
            set_state(&mut response, state);
            response
        };
        if let Some(found) = self.front.look(key, policy, fetch) {
            let response = from_cache(&found.value, found.state);
            outcome.cache = found.state.as_str();
            self.record(&exchange, &call, method, outcome);
            return response;
        }
        let got = match policy.coalesce {
            true => self.front.fetch(key, policy, fetch).await,
            false => Got::Alone,
        };
        let mut upstream = None;
        let response = match got {
            Got::Found(found) => {
                outcome.cache = found.state.as_str();
                from_cache(&found.value, found.state)
            }
            Got::Shared(fetched, Some(value)) => {
                upstream = fetched.upstream.clone();
                let mut response = from_cache(&value, State::Miss);
                if let Ok(whole) = &fetched.answer {
                    *response.status_mut() = whole.status;
                    let headers = response.headers_mut();
                    for name in [
                        header::CACHE_CONTROL,
                        header::CONTENT_TYPE,
                        header::RETRY_AFTER,
                    ] {
                        if let Some(value) = whole.headers.get(&name) {
                            headers.insert(name, value.clone());
                        }
                    }
                    if let Some(age) = age(&whole.headers) {
                        headers.insert(header::AGE, age.into());
                    }
                }
                response
            }
            Got::Own(fetched) | Got::Shared(fetched, None) => {
                upstream = fetched.upstream.clone();
                let mut response = match &fetched.answer {
                    Ok(whole) => {
                        let mut response =
                            Response::new(Body::from(whole.body.clone()));
                        *response.status_mut() = whole.status;
                        *response.headers_mut() = whole.headers.clone();
                        response
                    }
                    Err(Broken::NoUpstream) => {
                        error(StatusCode::SERVICE_UNAVAILABLE, NO_UPSTREAM)
                    }
                    Err(_) => {
                        json_answer(StatusCode::OK, failure(UPSTREAM_ERROR, id))
                    }
                };
                set_state(&mut response, State::Miss);
                response
            }
            Got::Alone => {
                let forward = exchange.forward(body.clone(), false);
                let reply = self.pool.send(&forward, &exchange.rule, None).await;
                upstream = reply.upstream.clone();
                let store = self.shared.store.clone();
                let policy = policy.clone();
                let end = move |whole: &Whole| {
                    let share = read(whole)
                        .map(|a| shareable(a, whole, &policy, origin));
                    if let Some(Share::Store(put)) = share {
                        store.set(key, put, policy.ttl);
                    }
                };
                let mut response = stream(reply, Some(Box::new(end)));
                set_state(&mut response, State::Miss);
                response
            }
            Got::Cooldown(until, fetched) => {
                upstream = fetched.and_then(|f| f.upstream.clone());
                outcome.text = COOLDOWN;
                let mut response = json_answer(
                    StatusCode::GATEWAY_TIMEOUT,
                    failure((COOLDOWN_CODE, COOLDOWN), id),
                );
                cooldown_headers(response.headers_mut(), until);
                set_state(&mut response, State::Miss);
                response
            }
            Got::Lost => {
                json_answer(StatusCode::OK, failure(UPSTREAM_ERROR, id))
            }
        };
        exchange.upstream = upstream;
        self.record(&exchange, &call, method, outcome);
        response
    }

    /// Without a CORS config, pages get what the upstream allows.
    fn allow_origins(
        &self,
        response: &mut Response,
        exchange: &Exchange,
        answer: &Answer,
    ) {
        if self.shared.cors.is_none()
            && answer.everyone
            && exchange.origin().is_some()
        {
            let headers = response.headers_mut();
            let everyone = HeaderValue::from_static("*");
            headers.insert(header::ACCESS_CONTROL_ALLOW_ORIGIN, everyone);
            add_vary_origin(headers);
        }
    }

    async fn batch(
        &self,
        mut exchange: Exchange,
        messages: Vec<Option<Message>>,
        rules: &Rules,
    ) -> Response {
        let size = messages.len();
        let origin = exchange.origin().is_some();
        let mut batch = Batch::default();
        let mut no_store = false;
        for message in messages {
            let call = match message.map(Call::new) {
                Some(Ok(call)) => call,
                bad => {
                    let id = match bad {
                        Some(Err(id)) => id,
                        _ => Some(Id::Null),
                    };
                    batch.denied += 1;
                    batch.refuse(INVALID, id.as_ref());
                    continue;
                }
            };
            let id = call.message.id.as_ref();
            let (rule, action) = find((self.section)(rules), &call);
            let rule_id = rule.map_or("default".into(), |r| r.id.clone());
            let log = |cache: &str, text: &str| {
                info!(
                    handler = self.name,
                    id = id.map(tracing::field::display),
                    method = call.method(),
                    cache,
                    source = %exchange.source,
                    rule_id = &*rule_id,
                    "request in batch {text}",
                );
            };
            if let Some(Err(_)) = rule.map(|r| r.take(exchange.source)) {
                log("n/a", "denied (policy)");
                batch.denied += 1;
                batch.refuse(RATE_LIMITED, id);
                continue;
            }
            if action == Action::Deny {
                log("n/a", "denied");
                batch.denied += 1;
                batch.refuse(UNAUTHORIZED, id);
                continue;
            }
            batch.allowed += 1;
            let cache = self.cacheable(&exchange, &call, rule);
            if let Some((key, _)) = cache {
                let found = self.shared.store.get(key);
                if let Some(Cached::Call(answer)) =
                    found.filter(|f| f.state == State::Hit).map(|f| f.value)
                {
                    log("hit", "allowed");
                    batch.hits += 1;
                    batch.replies.push(Some(answer.message.text(id)));
                    continue;
                }
                if let Some(until) = self.shared.store.cooldown(key) {
                    log("miss", COOLDOWN);
                    let left = until.saturating_duration_since(Instant::now());
                    let data = json!({"retryAfter": seconds_up(left).max(1)});
                    let error = (COOLDOWN_CODE, COOLDOWN);
                    let text = Message::failure(error, data).text(id);
                    batch.replies.push(Some(text));
                    no_store = true;
                    continue;
                }
            }
            log("miss", "allowed");
            batch.waiting.push(Waiting {
                place: batch.replies.len(),
                call,
                rule: rule_id,
                cache: cache.map(|(key, policy)| (key, policy.clone())),
            });
            batch.replies.push(None);
        }
        no_store |= self.ask(&mut exchange, &mut batch, origin).await;
        let replies: Vec<String> = batch.replies.into_iter().flatten().collect();
        if replies.is_empty() {
            return empty(StatusCode::OK);
        }
        let mut response =
            json_answer(StatusCode::OK, format!("[{}]", replies.join(",")));
        if no_store {
            let no_store = HeaderValue::from_static("no-store");
            response
                .headers_mut()
                .insert(header::CACHE_CONTROL, no_store);
        }
        let duration = exchange.start.elapsed();
        if self.shared.config.metrics.enable {
            self.batches
                .with_label_values(&[size_class(size)])
                .observe(duration.as_secs_f64());
        }
        info!(
            handler = self.name,
            requests = size,
            allowed = batch.allowed,
            denied = batch.denied,
            cache_hits = batch.hits,
            cache_misses = batch.waiting.len(),
            duration = duration.as_nanos() as u64,
            source = %exchange.source,
            "processed batch of requests",
        );
        response
    }

    /// Gets the missing answers of a batch. Returns whether one of them was a
    /// timeout, which nobody should store.
    async fn ask(
        &self,
        exchange: &mut Exchange,
        batch: &mut Batch,
        origin: bool,
    ) -> bool {
        let Some(first) = batch.waiting.first() else {
            return false;
        };
        let same = batch.waiting.iter().all(|w| w.rule == first.rule);
        exchange.rule = if same {
            first.rule.clone()
        } else {
            "batch".into()
        };
        let texts: Vec<String> = batch
            .waiting
            .iter()
            .map(|w| w.call.message.text(w.call.message.id.as_ref()))
            .collect();
        let body = Bytes::from(format!("[{}]", texts.join(",")));
        let forward = exchange.forward(body, false);
        let limit = self.shared.fetch_limit(false);
        let fetched = self.pool.fetch(&forward, &exchange.rule, limit).await;
        exchange.upstream = fetched.upstream;
        let whole = fetched.answer.ok();
        let mut answers = whole.as_ref().map(by_id).unwrap_or_default();
        let mut late = false;
        for waiting in &batch.waiting {
            let method = waiting.call.method();
            let Some(id) = &waiting.call.message.id else {
                continue;
            };
            let answer = answers.remove(id).flatten();
            let (Some(answer), Some(whole)) = (answer, &whole) else {
                let text = failure(UPSTREAM_ERROR, Some(id));
                batch.replies[waiting.place] = Some(text);
                continue;
            };
            batch.replies[waiting.place] = Some(answer.text(Some(id)));
            let Some((key, policy)) = &waiting.cache else {
                continue;
            };
            if whole.status == StatusCode::OK
                && !policy.cooldown.is_zero()
                && execution_timed_out(method, &answer)
            {
                self.shared.store.start_cooldown(*key, policy.cooldown);
                late = true;
            }
            let answer = Answer {
                message: answer,
                suffix: String::new(),
                everyone: false,
            };
            if let Share::Store(put) = shareable(answer, whole, policy, origin) {
                self.shared.store.set(*key, put, policy.ttl);
            }
        }
        late
    }

    fn record(
        &self,
        exchange: &Exchange,
        call: &Call,
        method: &str,
        outcome: Outcome,
    ) {
        let upstream = exchange.upstream.as_deref().unwrap_or("");
        let duration = exchange.start.elapsed();
        if self.shared.config.metrics.enable {
            self.durations
                .with_label_values(&[
                    method,
                    outcome.cache,
                    outcome.action.as_str(),
                    &exchange.rule,
                    upstream,
                ])
                .observe(duration.as_secs_f64());
        }
        info!(
            handler = self.name,
            id = call.message.id.as_ref().map(tracing::field::display),
            method = call.method(),
            cache = outcome.cache,
            duration = duration.as_nanos() as u64,
            source = %exchange.source,
            rule_id = &*exchange.rule,
            upstream,
            "request {}",
            outcome.text,
        );
    }
}

/// The calls of a batch, in the order of the client.
#[derive(Default)]
struct Batch {
    /// Notifications have none.
    replies: Vec<Option<String>>,
    waiting: Vec<Waiting>,
    allowed: usize,
    denied: usize,
    hits: usize,
}

/// A call that the upstream has to answer.
struct Waiting {
    /// The index of its reply.
    place: usize,
    call: Call,
    rule: Arc<str>,
    cache: Option<(Key, CachePolicy)>,
}

impl Batch {
    fn refuse(&mut self, error: (i64, &str), id: Option<&Id>) {
        self.replies.push(id.map(|id| failure(error, Some(id))));
    }
}

/// The answers of a batch. An ID that comes twice belongs to none of them.
fn by_id(whole: &Whole) -> HashMap<Id, Option<Message>> {
    let text = String::from_utf8_lossy(&whole.body);
    let messages = match Parsed::read(&text) {
        Ok(Parsed::One(message)) => vec![Some(message)],
        Ok(Parsed::Many(messages)) if messages.iter().all(Option::is_some) => {
            messages
        }
        _ => {
            if !text.trim().is_empty() {
                warn!("error parsing upstream batch response");
            }
            Vec::new()
        }
    };
    let mut answers = HashMap::new();
    for mut message in messages.into_iter().flatten() {
        if let Some(id) = message.id.take() {
            answers
                .entry(id)
                .and_modify(|first| *first = None)
                .or_insert(Some(message));
        }
    }
    answers
}

fn read(whole: &Whole) -> Option<Answer> {
    let text = String::from_utf8_lossy(&whole.body);
    let end = text.trim_end_matches([' ', '\t', '\r', '\n']).len();
    Some(Answer {
        message: Message::read(&text).ok()?,
        suffix: text[end..].to_string(),
        everyone: false,
    })
}

/// Who may get this answer. `whole` is the HTTP answer that it came in.
fn shareable(
    mut answer: Answer,
    whole: &Whole,
    policy: &CachePolicy,
    origin: bool,
) -> Share<Cached> {
    let status = whole.status.as_u16();
    if !wanted_with_status(&answer.message, policy, status)
        || !storable(&whole.headers, origin, false)
    {
        return Share::No;
    }
    answer.everyone = origin && allows_everyone(&whole.headers);
    let stale = stale_window(&whole.headers, policy.stale);
    Share::Store(answer.into_put(stale))
}

fn size_class(size: usize) -> &'static str {
    match size {
        0..=1 => "1",
        2..=5 => "2-5",
        6..=10 => "6-10",
        11..=50 => "11-50",
        51..=100 => "51-100",
        101..=500 => "101-500",
        _ => "500+",
    }
}
