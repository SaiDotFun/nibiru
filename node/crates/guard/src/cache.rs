//! The response cache that all proxies share, and the way that each of them
//! uses it: look up, serve stale answers during a refresh, and let equal
//! requests wait for one fetch.

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::future::Future;
use std::hash::{BuildHasher, Hash, RandomState};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use futures_util::future::{FutureExt, Shared};
use tokio::sync::oneshot;

use crate::config::CacheMemory;
use crate::rules::CachePolicy;

/// Counted for each entry on top of its content.
const OVERHEAD: u64 = 264;

#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct Key {
    /// Which proxy the entry belongs to.
    owner: &'static str,
    hash: u64,
    /// Marks a request that timed out, and holds no answer.
    cooldown: bool,
}

/// The state of an answer, for `X-Cosmoguard-Cache` and the metrics.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum State {
    Hit,
    Miss,
    /// Old, but good enough while a new one is fetched.
    Stale,
}

impl State {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Hit => "hit",
            Self::Miss => "miss",
            Self::Stale => "stale",
        }
    }
}

#[derive(Clone, Debug)]
pub struct Found<V> {
    pub value: V,
    pub state: State,
    pub age: Duration,
}

/// `V` holds the answers of every proxy, so that they share one budget.
pub struct Store<V> {
    /// Random for each process: clients cannot make two requests that share
    /// a key.
    hasher: RandomState,
    max_bytes: u64,
    max_items: u64,
    on_evict: Box<dyn Fn(&'static str) + Send + Sync>,
    inner: Mutex<Inner<V>>,
}

struct Inner<V> {
    entries: HashMap<Key, Entry<V>>,
    /// The least recently used one first.
    order: BTreeMap<u64, Key>,
    expiry: BTreeSet<(Instant, Key)>,
    bytes: u64,
    clock: u64,
}

struct Entry<V> {
    /// `None` for a cooldown.
    value: Option<V>,
    cost: u64,
    used: u64,
    stored: Instant,
    fresh_until: Instant,
    expires: Instant,
}

/// A time that is never reached in practice.
fn after(now: Instant, time: Duration) -> Instant {
    now + time.min(Duration::from_secs(1 << 32))
}

impl<V: Clone> Store<V> {
    /// A limit of 0 is no limit. `on_evict` hears of entries that had to go
    /// before their time.
    pub fn new(
        max_bytes: u64,
        max_items: u64,
        on_evict: impl Fn(&'static str) + Send + Sync + 'static,
    ) -> Self {
        let most = |n| if n == 0 { u64::MAX } else { n };
        Self {
            hasher: RandomState::new(),
            max_bytes: most(max_bytes),
            max_items: most(max_items),
            on_evict: Box::new(on_evict),
            inner: Mutex::new(Inner {
                entries: HashMap::new(),
                order: BTreeMap::new(),
                expiry: BTreeSet::new(),
                bytes: 0,
                clock: 0,
            }),
        }
    }

    pub fn key(&self, owner: &'static str, parts: impl Hash) -> Key {
        Key {
            owner,
            hash: self.hasher.hash_one(parts),
            cooldown: false,
        }
    }

    pub fn get(&self, key: Key) -> Option<Found<V>> {
        let inner = &mut *self.inner.lock().unwrap();
        let now = Instant::now();
        let entry = inner.entries.get_mut(&key)?;
        if entry.expires <= now {
            inner.remove(key);
            return None;
        }
        inner.order.remove(&entry.used);
        inner.clock += 1;
        entry.used = inner.clock;
        inner.order.insert(entry.used, key);
        Some(Found {
            value: entry.value.clone()?,
            state: match now < entry.fresh_until {
                true => State::Hit,
                false => State::Stale,
            },
            age: now - entry.stored,
        })
    }

    /// When the cooldown of a request ends, if there is one.
    pub fn cooldown(&self, key: Key) -> Option<Instant> {
        let key = Key {
            cooldown: true,
            ..key
        };
        let until = self.inner.lock().unwrap().entries.get(&key)?.expires;
        (until > Instant::now()).then_some(until)
    }

    /// The upstream needed too long, and is not asked again until then.
    pub fn start_cooldown(&self, key: Key, length: Duration) -> Instant {
        let key = Key {
            cooldown: true,
            ..key
        };
        self.insert(key, None, 0, length, Duration::ZERO)
    }

    /// `cost`: the bytes that the value holds.
    pub fn set(&self, key: Key, put: Put<V>, ttl: Duration) {
        self.insert(key, Some(put.value), put.cost, ttl, put.stale);
    }

    fn insert(
        &self,
        key: Key,
        value: Option<V>,
        cost: usize,
        ttl: Duration,
        stale: Duration,
    ) -> Instant {
        let now = Instant::now();
        let fresh_until = after(now, ttl);
        let expires = after(fresh_until, stale);
        let cost = cost as u64 + OVERHEAD;
        let mut evicted = Vec::new();
        {
            let inner = &mut *self.inner.lock().unwrap();
            inner.remove(key);
            while let Some(&(expires, key)) = inner.expiry.first() {
                if expires > now {
                    break;
                }
                inner.remove(key);
            }
            if cost > self.max_bytes {
                evicted.push(key);
            } else {
                while inner.bytes + cost > self.max_bytes
                    || inner.entries.len() as u64 >= self.max_items
                {
                    let Some((_, &oldest)) = inner.order.first_key_value()
                    else {
                        break;
                    };
                    inner.remove(oldest);
                    evicted.push(oldest);
                }
                inner.clock += 1;
                inner.order.insert(inner.clock, key);
                inner.expiry.insert((expires, key));
                inner.bytes += cost;
                inner.entries.insert(
                    key,
                    Entry {
                        value,
                        cost,
                        used: inner.clock,
                        stored: now,
                        fresh_until,
                        expires,
                    },
                );
            }
        }
        evicted.iter().for_each(|k| (self.on_evict)(k.owner));
        expires
    }
}

impl<V> Inner<V> {
    fn remove(&mut self, key: Key) {
        if let Some(entry) = self.entries.remove(&key) {
            self.order.remove(&entry.used);
            self.expiry.remove(&(entry.expires, key));
            self.bytes -= entry.cost;
        }
    }
}

/// How many bytes the cache may hold; 0 is no limit. `available` is the memory
/// limit of the container, if there is one.
pub fn budget(config: &CacheMemory, available: Option<u64>) -> u64 {
    const MIB128: u64 = 128 << 20;
    if let Some(bytes) = config.max_bytes {
        return bytes;
    }
    let Some(available) = available.filter(|a| *a > 0) else {
        return MIB128;
    };
    let part = |f: f64| (available as f64 * f) as u64;
    let reserve = match config.reserve_fraction {
        Some(f) => part(f),
        None => part(0.2).max(MIB128).min(part(0.5)),
    };
    (((available - reserve) as f64 * 0.4) as u64).max(1)
}

/// The memory limit of this container.
pub fn container_memory() -> Option<u64> {
    [
        "/sys/fs/cgroup/memory.max",
        "/sys/fs/cgroup/memory/memory.limit_in_bytes",
    ]
    .iter()
    .filter_map(|file| std::fs::read_to_string(file).ok()?.trim().parse().ok())
    // The older file has a huge number when there is no limit.
    .find(|limit| *limit < 1 << 60)
}

/// A value on its way into the store.
#[derive(Clone, Debug)]
pub struct Put<V> {
    pub value: V,
    /// The bytes that it holds.
    pub cost: usize,
    /// How long it may be served after its time.
    pub stale: Duration,
}

/// What a fetch brought. `W` is the whole answer, cheap to clone.
#[derive(Clone)]
pub struct Fresh<W, V> {
    pub whole: W,
    pub share: Share<V>,
    /// The upstream took too long.
    pub timed_out: bool,
}

/// Who may have an answer besides the client that asked first.
#[derive(Clone)]
pub enum Share<V> {
    /// Everyone, also later.
    Store(Put<V>),
    /// Everyone who waits for it now. For errors.
    Waiting,
    /// Nobody.
    No,
}

/// The answer for one request.
pub enum Got<W, V> {
    /// In the cache.
    Found(Found<V>),
    /// Fetched for this request.
    Own(W),
    /// Fetched for an equal one.
    Shared(W, Option<V>),
    /// An equal request got an answer that is only for its client.
    Alone,
    /// Not asked again before this time. With an answer when it was asked
    /// just now.
    Cooldown(Instant, Option<W>),
    /// The fetch ended without a result, which is a bug.
    Lost,
}

/// The cache as one proxy uses it.
pub struct Front<W, V> {
    pub store: Arc<Store<V>>,
    /// Fetches that run now. Equal requests wait for one of them.
    flights: Mutex<HashMap<Key, Flight<W, V>>>,
}

type Flight<W, V> = Shared<oneshot::Receiver<Landed<W, V>>>;

#[derive(Clone)]
enum Landed<W, V> {
    Found(Found<V>),
    Fresh(Fresh<W, V>),
    Cooldown(Instant, Option<W>),
}

/// Removes a flight at its end, also when it panics.
struct Running<
    W: Send + Sync + Clone + 'static,
    V: Send + Sync + Clone + 'static,
> {
    front: Arc<Front<W, V>>,
    key: Key,
}

impl<W, V> Drop for Running<W, V>
where
    W: Clone + Send + Sync + 'static,
    V: Clone + Send + Sync + 'static,
{
    fn drop(&mut self) {
        self.front.flights.lock().unwrap().remove(&self.key);
    }
}

impl<W, V> Front<W, V>
where
    W: Clone + Send + Sync + 'static,
    V: Clone + Send + Sync + 'static,
{
    pub fn new(store: Arc<Store<V>>) -> Arc<Self> {
        Arc::new(Self {
            store,
            flights: Mutex::default(),
        })
    }

    /// Looks into the cache. A stale answer starts a refresh. `fetch` is told
    /// whether it is for a refresh.
    pub fn look<F>(
        self: &Arc<Self>,
        key: Key,
        policy: &CachePolicy,
        fetch: impl FnOnce(bool) -> F,
    ) -> Option<Found<V>>
    where
        F: Future<Output = Fresh<W, V>> + Send + 'static,
    {
        let found = self.store.get(key)?;
        if found.state == State::Stale {
            let (front, ttl) = (self.clone(), policy.ttl);
            // It runs on its own.
            let _ = self.flight(key, || {
                let fetch = fetch(true);
                async move { front.land(key, ttl, fetch.await) }
            });
        }
        Some(found)
    }

    /// Fetches after `look` found nothing. The fetch goes on when the caller
    /// leaves.
    pub async fn fetch<F>(
        self: &Arc<Self>,
        key: Key,
        policy: &CachePolicy,
        fetch: impl Fn(bool) -> F,
    ) -> Got<W, V>
    where
        F: Future<Output = Fresh<W, V>> + Send + 'static,
    {
        let arrived = Instant::now();
        let (ttl, cooldown) = (policy.ttl, policy.cooldown);
        loop {
            let (flight, own) = self.flight(key, || {
                let (front, fetch) = (self.clone(), fetch(false));
                async move {
                    // Another flight may have ended just before this one.
                    if let Some(found) = front.store.get(key) {
                        return Landed::Found(found);
                    }
                    if let Some(until) = front.store.cooldown(key) {
                        return Landed::Cooldown(until, None);
                    }
                    let fresh = fetch.await;
                    if fresh.timed_out && !cooldown.is_zero() {
                        let until = front.store.start_cooldown(key, cooldown);
                        return Landed::Cooldown(until, Some(fresh.whole));
                    }
                    front.land(key, ttl, fresh)
                }
            });
            return match flight.await {
                Err(_) => Got::Lost,
                Ok(Landed::Cooldown(until, whole)) => {
                    // It ended while this request waited, so it does not
                    // count.
                    let over = until <= Instant::now()
                        && (whole.is_none() || arrived >= until);
                    if over {
                        continue;
                    }
                    Got::Cooldown(until, whole)
                }
                Ok(Landed::Found(found)) => {
                    let again = self.look(key, policy, &fetch);
                    Got::Found(again.unwrap_or(found))
                }
                Ok(Landed::Fresh(fresh)) if own => Got::Own(fresh.whole),
                Ok(Landed::Fresh(fresh)) => match fresh.share {
                    Share::Store(put) => {
                        Got::Shared(fresh.whole, Some(put.value))
                    }
                    Share::Waiting => Got::Shared(fresh.whole, None),
                    Share::No => Got::Alone,
                },
            };
        }
    }

    fn land(&self, key: Key, ttl: Duration, fresh: Fresh<W, V>) -> Landed<W, V> {
        if let Share::Store(put) = &fresh.share {
            self.store.set(key, put.clone(), ttl);
        }
        Landed::Fresh(fresh)
    }

    /// Joins the flight for this key, or starts one. Returns whether it did.
    fn flight<F>(
        self: &Arc<Self>,
        key: Key,
        work: impl FnOnce() -> F,
    ) -> (Flight<W, V>, bool)
    where
        F: Future<Output = Landed<W, V>> + Send + 'static,
    {
        let mut flights = self.flights.lock().unwrap();
        if let Some(flight) = flights.get(&key) {
            return (flight.clone(), false);
        }
        let (send, receive) = oneshot::channel();
        let flight = receive.shared();
        flights.insert(key, flight.clone());
        let running = Running {
            front: self.clone(),
            key,
        };
        let work = work();
        tokio::spawn(async move {
            let result = work.await;
            drop(running);
            // Nobody waits anymore, and that is fine.
            let _ = send.send(result);
        });
        (flight, true)
    }
}

#[cfg(test)]
mod tests {
    use std::sync::atomic::{AtomicU32, Ordering};

    use super::*;

    const HOUR: Duration = Duration::from_secs(3600);

    fn put(value: u32, cost: usize) -> Put<u32> {
        Put {
            value,
            cost,
            stale: Duration::ZERO,
        }
    }

    #[test]
    fn the_least_recently_used_entries_make_room() {
        let evicted = Arc::new(AtomicU32::new(0));
        let count = evicted.clone();
        let store = Store::new(3 * (OVERHEAD + 100), 0, move |owner| {
            assert_eq!(owner, "lcd");
            count.fetch_add(1, Ordering::Relaxed);
        });
        let key = |n: u8| store.key("lcd", n);
        let get = |n| store.get(key(n)).map(|f| f.value);
        for n in 1..=3 {
            store.set(key(n), put(n.into(), 100), HOUR);
        }
        assert_eq!(get(1), Some(1));
        store.set(key(4), put(4, 100), HOUR);
        assert_eq!((get(2), get(1)), (None, Some(1)));
        store.set(key(5), put(5, 10_000), HOUR);
        assert_eq!((get(5), get(4)), (None, Some(4)));
        assert_eq!(evicted.load(Ordering::Relaxed), 2);
        store.set(key(4), put(9, 1), HOUR);
        assert_eq!(get(4), Some(9));
        let inner = store.inner.lock().unwrap();
        assert_eq!(inner.bytes, 3 * OVERHEAD + 201);
        assert_eq!((inner.order.len(), inner.expiry.len()), (3, 3));
    }

    #[test]
    fn entries_get_stale_and_leave() {
        let store = Store::new(0, 0, |_| {});
        let key = |n: u8| store.key("lcd", n);
        store.set(key(1), put(1, 0), Duration::ZERO);
        store.set(key(2), put(2, 0), Duration::ZERO);
        assert!(store.get(key(1)).is_none());
        let stale = Put {
            stale: HOUR,
            ..put(3, 0)
        };
        store.set(key(3), stale, Duration::ZERO);
        assert_eq!(store.get(key(3)).unwrap().state, State::Stale);
        assert_eq!(store.inner.lock().unwrap().entries.len(), 1);
        store.start_cooldown(key(4), HOUR);
        assert!(store.cooldown(key(4)).is_some());
        assert!(store.get(key(4)).is_none());
        assert!(store.cooldown(key(3)).is_none());
    }

    #[test]
    fn the_budget_follows_the_container() {
        let auto = CacheMemory::default();
        assert_eq!(budget(&auto, None), 128 << 20);
        let gib = 1u64 << 30;
        assert_eq!(budget(&auto, Some(gib)), 343_597_384);
        // At most half of a small container is kept free.
        assert_eq!(budget(&auto, Some(200 << 20)), 40 << 20);
        let mut fixed = auto;
        fixed.max_bytes = Some(0);
        assert_eq!(budget(&fixed, Some(gib)), 0);
    }

    fn policy() -> CachePolicy {
        CachePolicy {
            ttl: HOUR,
            ..CachePolicy::default()
        }
    }

    type Counted = Arc<Front<u32, u32>>;

    /// A fetch that counts its runs.
    fn counted(
        runs: &Arc<AtomicU32>,
        share: fn(u32) -> Share<u32>,
        timed_out: bool,
    ) -> impl Fn(bool) -> futures_util::future::BoxFuture<'static, Fresh<u32, u32>>
    {
        let runs = runs.clone();
        move |_| {
            let runs = runs.clone();
            async move {
                tokio::task::yield_now().await;
                let whole = runs.fetch_add(1, Ordering::Relaxed);
                Fresh {
                    whole,
                    share: share(whole),
                    timed_out,
                }
            }
            .boxed()
        }
    }

    #[tokio::test]
    async fn equal_requests_share_a_fetch() {
        let front: Counted = Front::new(Arc::new(Store::new(0, 0, |_| {})));
        let key = front.store.key("lcd", 1);
        let runs = Arc::default();
        let stored = counted(&runs, |n| Share::Store(put(n, 0)), false);
        let policy = policy();
        let (a, b) = tokio::join!(
            front.fetch(key, &policy, &stored),
            front.fetch(key, &policy, &stored)
        );
        assert!(matches!(a, Got::Own(0)));
        assert!(matches!(b, Got::Shared(0, Some(0))));
        let c = front.fetch(key, &policy, &stored).await;
        assert!(matches!(c, Got::Found(Found { value: 0, .. })));

        let key = front.store.key("lcd", 2);
        let private = counted(&runs, |_| Share::No, false);
        let (a, b) = tokio::join!(
            front.fetch(key, &policy, &private),
            front.fetch(key, &policy, &private)
        );
        assert!(matches!((a, b), (Got::Own(1), Got::Alone)));
        assert!(front.store.get(key).is_none());
        assert!(front.flights.lock().unwrap().is_empty());
    }

    #[tokio::test]
    async fn stale_answers_are_refreshed_once() {
        let front: Counted = Front::new(Arc::new(Store::new(0, 0, |_| {})));
        let key = front.store.key("lcd", 1);
        let stale = Put {
            stale: HOUR,
            ..put(77, 0)
        };
        front.store.set(key, stale, Duration::ZERO);
        let runs = Arc::default();
        let fetch = counted(&runs, |n| Share::Store(put(n, 0)), false);
        for _ in 0..3 {
            let found = front.look(key, &policy(), &fetch).unwrap();
            assert_eq!((found.value, found.state), (77, State::Stale));
        }
        while front.store.get(key).unwrap().state == State::Stale {
            tokio::task::yield_now().await;
        }
        assert_eq!(runs.load(Ordering::Relaxed), 1);
    }

    #[tokio::test]
    async fn a_timeout_starts_a_cooldown() {
        let front: Counted = Front::new(Arc::new(Store::new(0, 0, |_| {})));
        let key = front.store.key("lcd", 1);
        let policy = CachePolicy {
            cooldown: Duration::from_millis(50),
            ..policy()
        };
        let runs = Arc::default();
        let fetch = counted(&runs, |_| Share::Waiting, true);
        let first = front.fetch(key, &policy, &fetch).await;
        assert!(matches!(first, Got::Cooldown(_, Some(0))));
        let second = front.fetch(key, &policy, &fetch).await;
        assert!(matches!(second, Got::Cooldown(_, None)));
        tokio::time::sleep(policy.cooldown).await;
        let third = front.fetch(key, &policy, &fetch).await;
        assert!(matches!(third, Got::Cooldown(_, Some(1))));
    }

    #[tokio::test]
    async fn a_panic_does_not_block_the_key() {
        let front: Counted = Front::new(Arc::new(Store::new(0, 0, |_| {})));
        let key = front.store.key("lcd", 1);
        let bad = |_| async { panic!("on purpose") };
        assert!(matches!(front.fetch(key, &policy(), bad).await, Got::Lost));
        let runs = Arc::default();
        let good = counted(&runs, |_| Share::No, false);
        let got = front.fetch(key, &policy(), good).await;
        assert!(matches!(got, Got::Own(0)));
    }
}
