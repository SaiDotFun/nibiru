use std::future::Future;
use std::sync::Arc;
use std::time::{Duration, Instant};

use nibiru_bft::BoxError;
use nibiru_bft_p2p::{NodeId, Peer, PeerEvent, Switch};
use nibiru_bft_types::proto::abci::response_apply_snapshot_chunk::Result as Applied;
use nibiru_bft_types::proto::abci::response_offer_snapshot::Result as Offered;
use nibiru_bft_types::proto::abci::*;
use nibiru_bft_types::proto::statesync::{self as pb, message::Sum};
use nibiru_bft_types::{Bytes, Commit, State, MAX_COMMIT_WAIT_MILLIS};
use nibiru_node_abci::Application;
use rand::seq::SliceRandom;
use tokio::sync::mpsc;
use tokio::time::{sleep, timeout};

use crate::chunks::Chunks;
use crate::message::{encode, read, CHUNK_CHANNEL, SNAPSHOT_CHANNEL};
use crate::pool::{Pool, Snapshot, PER_PEER};

const TICK: Duration = Duration::from_millis(100);
const MIN_DISCOVERY: Duration = Duration::from_secs(5);
const PROVIDER_TIME: Duration = Duration::from_secs(60);
/// Rejects a snapshot whose next chunk nobody has sent for this long.
const CHUNK_TIME: Duration =
    Duration::from_secs(if cfg!(test) { 3 } else { 120 });
/// Questions of peers that wait for the application.
const QUESTIONS: usize = 64;

/// Go's `[statesync]` settings, with its defaults.
#[derive(Clone, Debug)]
pub struct Config {
    /// How long to collect offers before choosing, at least 5 seconds. With
    /// zero, a sync fails as soon as there is no offer left.
    pub discovery_time: Duration,
    /// When to ask another peer for a chunk.
    pub chunk_request_timeout: Duration,
    /// Chunks to fetch ahead of the application.
    pub chunk_fetchers: usize,
    pub max_snapshot_chunks: u32,
}

impl Default for Config {
    fn default() -> Self {
        Self {
            discovery_time: Duration::from_secs(15),
            chunk_request_timeout: Duration::from_secs(10),
            chunk_fetchers: 4,
            max_snapshot_chunks: 100_000,
        }
    }
}

/// Where the trusted state comes from: the light client.
pub trait StateProvider: Send {
    /// The verified state after the block at `height`, and that block's commit.
    /// Its app hash and results hash are in the header at `height + 1`, and its
    /// next validators at `height + 2`. Dropped if it takes over a minute.
    fn state_at(
        &mut self,
        height: i64,
    ) -> impl Future<Output = Result<(State, Commit), ProviderError>> + Send;
}

#[derive(Debug, thiserror::Error)]
pub enum ProviderError {
    /// Not at this height. Sync tries another snapshot.
    #[error("no verified state: {0}")]
    Unavailable(BoxError),
    /// Ends the sync, for example if no witness is left.
    #[error("cannot verify any state: {0}")]
    Fatal(BoxError),
}

#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error("no suitable snapshot found")]
    NoSnapshot,
    #[error("the application aborted state sync")]
    Aborted,
    #[error("the switch stopped")]
    Stopped,
    #[error("application failed: {0}")]
    Application(#[from] nibiru_node_types::Error),
    #[error("application call failed: {0}")]
    Task(#[from] tokio::task::JoinError),
    #[error(transparent)]
    Provider(ProviderError),
    /// The application holds a wrong state now. Reset it before another try.
    #[error("restored application is wrong: {0}")]
    WrongState(String),
}

/// Why one snapshot was not restored.
enum Failure {
    Snapshot(String),
    Format,
    Senders,
    /// The application wants to start again.
    Retry,
    Fatal(Error),
}

impl From<Error> for Failure {
    fn from(e: Error) -> Self {
        Self::Fatal(e)
    }
}

/// Handles both channels of one node. It always answers what peers ask, and
/// can restore a new node with [`Self::sync`].
pub struct StateSync {
    events: mpsc::Receiver<PeerEvent>,
    app: Arc<dyn Application>,
    config: Config,
    questions: mpsc::Sender<(Arc<Peer>, Sum)>,
}

impl StateSync {
    /// `events` is the queue of [`SNAPSHOT_CHANNEL`] and [`CHUNK_CHANNEL`].
    /// Call this on a tokio runtime.
    pub fn new(
        events: mpsc::Receiver<PeerEvent>,
        app: Arc<dyn Application>,
        config: Config,
    ) -> Self {
        let (questions, queue) = mpsc::channel(QUESTIONS);
        let answering = app.clone();
        tokio::task::spawn_blocking(move || answer_all(&*answering, queue));
        Self {
            events,
            app,
            config,
            questions,
        }
    }

    /// Restores an empty application. Then save the state with
    /// `Store::bootstrap` and the commit with `Store::save_seen_commit`, run
    /// [`Self::serve`], and go on with block sync.
    pub async fn sync(
        &mut self,
        switch: &Switch,
        provider: &mut impl StateProvider,
    ) -> Result<(State, Commit), Error> {
        let mut discovery = self.config.discovery_time;
        if !discovery.is_zero() {
            discovery = discovery.max(MIN_DISCOVERY);
        }
        let mut sync = Sync {
            node: self,
            switch,
            pool: Pool::default(),
            fetching: None,
        };
        sync.ask_for_snapshots();
        sync.during(sleep(discovery)).await?;
        loop {
            let Some(snapshot) = sync.pool.best() else {
                if discovery.is_zero() {
                    return Err(Error::NoSnapshot);
                }
                sync.ask_for_snapshots();
                sync.during(sleep(discovery)).await?;
                continue;
            };
            let (height, format) = (snapshot.height, snapshot.format);
            tracing::info!(height, format, "restoring a snapshot");
            let result = sync.restore(&snapshot, provider).await;
            sync.fetching = None;
            match result {
                Ok(restored) => return Ok(restored),
                Err(Failure::Fatal(e)) => return Err(e),
                Err(Failure::Retry) => {
                    tracing::info!(height, format, "starting again")
                }
                Err(Failure::Snapshot(reason)) => {
                    tracing::warn!(height, format, reason, "rejected snapshot");
                    sync.pool.reject(snapshot);
                }
                Err(Failure::Format) => {
                    tracing::info!(format, "rejected snapshot format");
                    sync.pool.reject_format(format);
                }
                Err(Failure::Senders) => {
                    for peer in sync.pool.peers(&snapshot) {
                        tracing::warn!(%peer, "rejected snapshot sender");
                        sync.pool.reject_peer(peer);
                    }
                }
            }
        }
    }

    /// Answers peers until the switch stops.
    pub async fn serve(mut self) {
        while let Some(event) = self.events.recv().await {
            if let PeerEvent::Message { peer, bytes, .. } = event {
                // Nobody asked for what this returns.
                let _ = self.receive(&peer, bytes);
            }
        }
    }

    /// Passes on a question. Returns an answer, or an error if the message was
    /// bad and the peer has been stopped.
    fn receive(
        &self,
        peer: &Arc<Peer>,
        bytes: Bytes,
    ) -> Result<Option<Sum>, ()> {
        match read(bytes, self.config.max_snapshot_chunks) {
            Ok(q @ (Sum::SnapshotsRequest(_) | Sum::ChunkRequest(_))) => {
                // A peer that hears nothing asks again.
                let _ = self.questions.try_send((peer.clone(), q));
                Ok(None)
            }
            Ok(answer) => Ok(Some(answer)),
            Err(e) => {
                peer.stop_for_error(e);
                Err(())
            }
        }
    }
}

/// A running sync.
struct Sync<'a> {
    node: &'a mut StateSync,
    switch: &'a Switch,
    pool: Pool,
    /// Set once the application accepts the snapshot.
    fetching: Option<(Snapshot, Chunks)>,
}

impl Sync<'_> {
    async fn restore(
        &mut self,
        snapshot: &Snapshot,
        provider: &mut impl StateProvider,
    ) -> Result<(State, Commit), Failure> {
        // `on_event` checked that it fits.
        let trusted = provider.state_at(snapshot.height as i64);
        let (mut state, commit) =
            match self.during(timeout(PROVIDER_TIME, trusted)).await? {
                Ok(Ok(trusted)) => trusted,
                Ok(Err(e @ ProviderError::Fatal(_))) => {
                    return Err(Error::Provider(e).into())
                }
                Ok(Err(e)) => return Err(Failure::Snapshot(e.to_string())),
                Err(e) => return Err(Failure::Snapshot(e.to_string())),
            };

        let offer = RequestOfferSnapshot {
            snapshot: Some(nibiru_bft_types::proto::abci::Snapshot {
                height: snapshot.height,
                format: snapshot.format,
                chunks: snapshot.chunks,
                hash: snapshot.hash.clone(),
                metadata: snapshot.metadata.clone(),
            }),
            app_hash: state.app_hash.clone(),
        };
        let answer = self.call(|app| app.offer_snapshot(offer)).await?;
        match answer.result() {
            Offered::Accept => {}
            Offered::Abort => return Err(Error::Aborted.into()),
            Offered::Reject => {
                return Err(Failure::Snapshot("refused the offer".into()))
            }
            Offered::RejectFormat => return Err(Failure::Format),
            Offered::RejectSender => return Err(Failure::Senders),
            Offered::Unknown => return Err(unknown_answer().into()),
        }

        self.fetching = Some((snapshot.clone(), Chunks::new(snapshot.chunks)));
        self.apply_chunks().await?;

        let info = self.call(|app| app.info(RequestInfo::default())).await?;
        check_restored(&mut state, &info)?;
        Ok((state, commit))
    }

    async fn apply_chunks(&mut self) -> Result<(), Failure> {
        let mut waiting_since = Instant::now();
        while let Some((_, chunks)) = &mut self.fetching {
            let Some(index) = chunks.next() else { break };
            let Some((sender, chunk)) = chunks.take(index) else {
                if waiting_since.elapsed() > CHUNK_TIME {
                    let reason = format!("nobody sent chunk {index}");
                    return Err(Failure::Snapshot(reason));
                }
                self.turn().await?;
                continue;
            };
            let request = RequestApplySnapshotChunk {
                index,
                chunk: chunk.clone(),
                sender: sender.to_string(),
            };
            let answer =
                self.call(|app| app.apply_snapshot_chunk(request)).await?;
            waiting_since = Instant::now();

            let Some((_, chunks)) = &mut self.fetching else {
                break;
            };
            let rejected: Vec<NodeId> = answer
                .reject_senders
                .iter()
                .filter_map(|id| id.parse().ok())
                .collect();
            for peer in &rejected {
                tracing::warn!(%peer, "rejected chunk sender");
                self.pool.reject_peer(*peer);
                chunks.discard_from(*peer);
            }
            for index in &answer.refetch_chunks {
                chunks.refetch(*index);
            }
            match answer.result() {
                Applied::Accept => {}
                Applied::Abort => return Err(Error::Aborted.into()),
                Applied::Retry if rejected.contains(&sender) => {
                    chunks.refetch(index)
                }
                Applied::Retry if answer.refetch_chunks.contains(&index) => {}
                Applied::Retry => chunks.retry(index, (sender, chunk)),
                Applied::RetrySnapshot => return Err(Failure::Retry),
                Applied::RejectSnapshot => {
                    let reason = format!("refused chunk {index}");
                    return Err(Failure::Snapshot(reason));
                }
                Applied::Unknown => return Err(unknown_answer().into()),
            }
        }
        Ok(())
    }

    /// Calls the application on a thread that may block.
    async fn call<T: Send + 'static>(
        &mut self,
        f: impl FnOnce(&dyn Application) -> nibiru_node_types::Result<T>
            + Send
            + 'static,
    ) -> Result<T, Error> {
        let app = self.node.app.clone();
        let call = tokio::task::spawn_blocking(move || f(&*app));
        Ok(self.during(call).await???)
    }

    /// Serves the channels until `work` is done.
    async fn during<T>(
        &mut self,
        work: impl Future<Output = T>,
    ) -> Result<T, Error> {
        tokio::pin!(work);
        loop {
            tokio::select! {
                done = &mut work => return Ok(done),
                turn = self.turn() => turn?,
            }
        }
    }

    /// Asks for chunks that are due, then waits a moment for one event. May be
    /// dropped at any time.
    async fn turn(&mut self) -> Result<(), Error> {
        self.ask_for_chunks();
        match timeout(TICK, self.node.events.recv()).await {
            Err(_) => {}
            Ok(None) => return Err(Error::Stopped),
            Ok(Some(event)) => self.on_event(event),
        }
        Ok(())
    }

    fn on_event(&mut self, event: PeerEvent) {
        let (peer, bytes) = match event {
            PeerEvent::Up(peer) => {
                peer.try_send(SNAPSHOT_CHANNEL.id, snapshots_request());
                return;
            }
            PeerEvent::Down { peer, .. } => {
                return self.pool.remove_peer(peer.id())
            }
            PeerEvent::Message { peer, bytes, .. } => (peer, bytes),
        };
        match self.node.receive(&peer, bytes) {
            Err(()) => self.pool.reject_peer(peer.id()),
            // No chain gets that high, but it is no reason to drop the peer.
            Ok(Some(Sum::SnapshotsResponse(m)))
                if i64::try_from(m.height).is_err() => {}
            Ok(Some(Sum::SnapshotsResponse(m))) => {
                let snapshot = Snapshot {
                    height: m.height,
                    format: m.format,
                    chunks: m.chunks,
                    hash: m.hash,
                    metadata: m.metadata,
                };
                self.pool.add(peer.id(), snapshot);
            }
            // A missing chunk is asked for again when its time is up.
            Ok(Some(Sum::ChunkResponse(m))) if !m.missing => {
                let Some((snapshot, chunks)) = &mut self.fetching else {
                    return;
                };
                if (m.height, m.format) == (snapshot.height, snapshot.format)
                    && self.pool.peers(snapshot).contains(&peer.id())
                {
                    chunks.add(m.index, (peer.id(), m.chunk));
                }
            }
            Ok(_) => {}
        }
    }

    fn ask_for_snapshots(&self) {
        self.switch
            .broadcast(SNAPSHOT_CHANNEL.id, snapshots_request());
    }

    fn ask_for_chunks(&mut self) {
        let Some((snapshot, chunks)) = &mut self.fetching else {
            return;
        };
        let config = &self.node.config;
        let due = chunks.due(
            Instant::now(),
            config.chunk_fetchers.max(1),
            config.chunk_request_timeout,
        );
        if due.is_empty() {
            return;
        }
        let peers = self.pool.peers(snapshot);
        for index in due {
            let peer = peers.choose(&mut rand::thread_rng());
            if let Some(peer) = peer.and_then(|id| self.switch.peer(id)) {
                let request = pb::ChunkRequest {
                    height: snapshot.height,
                    format: snapshot.format,
                    index,
                };
                peer.try_send(
                    CHUNK_CHANNEL.id,
                    encode(Sum::ChunkRequest(request)),
                );
            }
        }
    }
}

fn unknown_answer() -> Error {
    Error::WrongState("unknown answer about a snapshot".into())
}

fn snapshots_request() -> Bytes {
    encode(Sum::SnapshotsRequest(pb::SnapshotsRequest {}))
}

/// Compares the application with the trusted state. Only the application knows
/// the commit wait, so this copies it.
fn check_restored(state: &mut State, info: &ResponseInfo) -> Result<(), Error> {
    let wrong = |what: String| Err(Error::WrongState(what));
    if info.app_version != state.version.app {
        return wrong(format!(
            "app version {}, expected {}",
            info.app_version, state.version.app
        ));
    }
    if info.last_block_app_hash != state.app_hash {
        return wrong(format!(
            "app hash {:?}, expected {:?}",
            info.last_block_app_hash, state.app_hash
        ));
    }
    if info.last_block_height != state.last_block_height {
        return wrong(format!(
            "height {}, expected {}",
            info.last_block_height, state.last_block_height
        ));
    }
    if let Some(wait) = &info.next_block_commit_wait {
        if wait.milliseconds > MAX_COMMIT_WAIT_MILLIS {
            return wrong(format!("commit wait {} ms", wait.milliseconds));
        }
        state.next_block_commit_wait_millis = Some(wait.milliseconds);
    }
    Ok(())
}

fn answer_all(
    app: &dyn Application,
    mut queue: mpsc::Receiver<(Arc<Peer>, Sum)>,
) {
    while let Some((peer, question)) = queue.blocking_recv() {
        if let Err(err) = answer(app, &peer, question) {
            tracing::error!(%err, "could not read a snapshot for a peer");
        }
    }
}

fn answer(
    app: &dyn Application,
    peer: &Peer,
    question: Sum,
) -> nibiru_node_types::Result<()> {
    if let Sum::ChunkRequest(m) = question {
        let request = RequestLoadSnapshotChunk {
            height: m.height,
            format: m.format,
            chunk: m.index,
        };
        let chunk = app.load_snapshot_chunk(request)?.chunk;
        let answer = pb::ChunkResponse {
            height: m.height,
            format: m.format,
            index: m.index,
            missing: chunk.is_empty(),
            chunk,
        };
        peer.try_send(CHUNK_CHANNEL.id, encode(Sum::ChunkResponse(answer)));
        return Ok(());
    }
    let list = app.list_snapshots(RequestListSnapshots {})?;
    let mut snapshots = list.snapshots;
    snapshots.sort_by_key(|s| std::cmp::Reverse((s.height, s.format)));
    for s in snapshots.into_iter().take(PER_PEER) {
        let answer = pb::SnapshotsResponse {
            height: s.height,
            format: s.format,
            chunks: s.chunks,
            hash: s.hash,
            metadata: s.metadata,
        };
        let answer = encode(Sum::SnapshotsResponse(answer));
        peer.try_send(SNAPSHOT_CHANNEL.id, answer);
    }
    Ok(())
}

#[cfg(test)]
#[path = "sync_test.rs"]
mod sync_test;
