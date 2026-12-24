use std::collections::BTreeMap;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use nibiru_bft::BoxError;
use nibiru_bft_p2p::{NodeId, Peer, PeerEvent, Switch};
use nibiru_bft_state::{Error, Executor, Store};
use nibiru_bft_types::{Address, Block, Bytes, ExtendedCommit, State};
use tokio::sync::{mpsc, oneshot};
use tokio::task::JoinHandle;
use tokio::time::MissedTickBehavior;

use crate::ahead::{decide, Ahead, Check, Refused};
use crate::message::{block_height, Message};
use crate::{Action, Scheduler, CHANNEL};

const TICK: Duration = Duration::from_millis(100);
/// How often to ask peers for their height, at the tip and behind it. Peers
/// do not announce new blocks on this channel.
const STATUS_AT_TIP: Duration = Duration::from_secs(1);
const STATUS_BEHIND: Duration = Duration::from_secs(10);
/// Questions of peers that wait for the store.
const QUESTIONS: usize = 1024;
/// How often to ask whether consensus can take over. The first time leaves room
/// for more than one peer to report its height.
const CHECK_TIP: Duration = Duration::from_secs(1);
/// Without a new block for this long, consensus takes over, whatever height
/// peers claim.
const NO_BLOCK_TIMEOUT: Duration = Duration::from_secs(30);

pub(crate) struct Downloaded {
    pub block: Arc<Block>,
    pub commit: Option<ExtendedCommit>,
}

/// What a peer wants to know.
pub(crate) enum Question {
    Status,
    Block(i64),
}

/// Applies the blocks of the network, one behind its tip, and answers what
/// peers ask on [`CHANNEL`]. The next block proves each block, so the last one
/// has to wait. Blocks are checked in parallel and applied in order. `state` is
/// the one after the last block in `store`.
///
/// Keeps `syncing` true while peers have more blocks to apply or there are none.
///
/// Returns when `events` closes, after the block at hand. After an error the
/// node must stop. Nothing uses `store` after the return.
pub async fn follow(
    events: mpsc::Receiver<PeerEvent>,
    switch: Switch,
    store: Arc<Store>,
    executor: Arc<Executor>,
    state: State,
    syncing: Arc<AtomicBool>,
) -> Result<(), BoxError> {
    run(events, switch, store, executor, state, syncing, None).await
}

/// Where consensus starts.
#[derive(Debug)]
pub struct Synced {
    /// After the last block in the store.
    pub state: State,
    /// The commit of that block, with vote extensions if its height has them.
    /// `None` before the first block.
    pub last_commit: Option<ExtendedCommit>,
}

/// Like [`follow`] until this node has caught up with its peers. Then sends
/// [`Synced`], once, and applies nothing more. From then on it only answers
/// peers, until `events` closes.
///
/// `me` is the address of this validator. With a third of the power it does not
/// wait for peers, since there is no new block without it. If `synced` closes
/// without a value, the result says why.
pub async fn catch_up(
    events: mpsc::Receiver<PeerEvent>,
    switch: Switch,
    store: Arc<Store>,
    executor: Arc<Executor>,
    state: State,
    me: Option<Address>,
    synced: oneshot::Sender<Synced>,
) -> Result<(), BoxError> {
    let hand_over = Some(HandOver { me, synced });
    let syncing = Arc::default();
    run(events, switch, store, executor, state, syncing, hand_over).await
}

struct HandOver {
    me: Option<Address>,
    synced: oneshot::Sender<Synced>,
}

async fn run(
    events: mpsc::Receiver<PeerEvent>,
    switch: Switch,
    store: Arc<Store>,
    executor: Arc<Executor>,
    state: State,
    syncing: Arc<AtomicBool>,
    hand_over: Option<HandOver>,
) -> Result<(), BoxError> {
    let (questions, queue) = mpsc::channel(QUESTIONS);
    let answering = store.clone();
    let answers =
        tokio::task::spawn_blocking(move || answer_all(&answering, queue));
    let result = async {
        let mut events = events;
        let asked = questions.clone();
        apply_all(
            &mut events,
            switch,
            store,
            executor,
            state,
            asked,
            &syncing,
            hand_over,
        )
        .await?;
        // Empty and closed, unless consensus took over.
        while let Some(event) = events.recv().await {
            only_answer(&questions, event);
        }
        Ok(())
    }
    .await;
    drop(questions);
    // Ends because `questions` is gone.
    answers.await?;
    result
}

/// Returns when `events` closes, or after the hand-over.
async fn apply_all(
    events: &mut mpsc::Receiver<PeerEvent>,
    switch: Switch,
    store: Arc<Store>,
    executor: Arc<Executor>,
    state: State,
    questions: Questions,
    syncing: &AtomicBool,
    mut hand_over: Option<HandOver>,
) -> Result<(), BoxError> {
    let started = Instant::now();
    let next = match state.last_block_height {
        0 => state.initial_height,
        last => last + 1,
    };
    let mut follower = Follower {
        peers: BTreeMap::new(),
        scheduler: Scheduler::new(Duration::ZERO, next, NO_BLOCK_TIMEOUT),
        questions,
    };
    let mut ahead = Ahead::new(&state);
    // Taken while a block is applied.
    let mut idle = Some(Tip {
        state,
        proven: None,
    });
    let mut running: Option<Running> = None;
    let mut status_at = Duration::ZERO;
    let mut check_tip_at = CHECK_TIP;
    let mut ticks = tokio::time::interval(TICK);
    ticks.set_missed_tick_behavior(MissedTickBehavior::Delay);
    loop {
        let actions = tokio::select! {
            event = events.recv() => {
                let Some(event) = event else { break };
                follower.on_event(started.elapsed(), event)
            }
            done = async { (&mut running.as_mut().unwrap().job).await }, if running.is_some() => {
                let senders = running.take().unwrap().senders;
                let (tip, rejected) = done??;
                let now = started.elapsed();
                let actions = match rejected {
                    None => {
                        let time = tip.state.last_block_time.unix_nanos();
                        follower.scheduler.applied(now, time, wall_clock());
                        follower.scheduler.tick(now)
                    }
                    Some(Refused { by_next, reason }) => {
                        let height = follower.scheduler.height();
                        let peer = senders[usize::from(by_next)];
                        tracing::warn!(height, %peer, reason, "refused a block");
                        follower.scheduler.rejected(now, peer)
                    }
                };
                ahead.applied(&tip.state);
                idle = Some(tip);
                actions
            }
            _ = ticks.tick() => follower.scheduler.tick(started.elapsed()),
        };
        follower.carry_out(actions);
        syncing.store(!follower.scheduler.synced(), Ordering::Relaxed);

        let now = started.elapsed();
        if let (Some(to), Some(tip)) = (&hand_over, &idle) {
            if now >= check_tip_at {
                check_tip_at = now + CHECK_TIP;
                let ready = follower.scheduler.caught_up(now)
                    || no_block_without(to.me.as_ref(), &tip.state);
                if ready {
                    let last = last_commit(&store, &tip.state)?;
                    if let Some(last_commit) = last {
                        let (to, tip) = (hand_over.take(), idle.take());
                        if let (Some(to), Some(Tip { state, .. })) = (to, tip) {
                            let height = state.last_block_height;
                            tracing::info!(height, "consensus takes over");
                            // Without a receiver the node is stopping.
                            let _ =
                                to.synced.send(Synced { state, last_commit });
                        }
                        return Ok(());
                    }
                    // The next synced block comes with its commit.
                    tracing::warn!("no commit for the last block yet");
                }
            }
        }
        let every = if follower.scheduler.at_tip() {
            STATUS_AT_TIP
        } else {
            STATUS_BEHIND
        };
        if now >= status_at + every {
            status_at = now;
            switch.broadcast(CHANNEL.id, Message::StatusRequest.encode());
        }
        let scheduler = &follower.scheduler;
        if let Some([(a, first), (b, next)]) = scheduler.pair(0) {
            if let Some(tip) = idle.take() {
                let (store, executor) = (store.clone(), executor.clone());
                let check = ahead.take(first, next);
                let (first, next) = (first.clone(), next.clone());
                let apply =
                    move || tip.apply(&store, &executor, &first, &next, check);
                let job = tokio::task::spawn_blocking(apply);
                running = Some(Running {
                    job,
                    senders: [*a, *b],
                });
            }
        }
        for n in 1..=ahead.blocks() {
            if let Some([(_, first), (_, next)]) = scheduler.pair(n) {
                ahead.start(first, next);
            }
        }
    }
    if let Some(running) = running {
        running.job.await??;
    }
    Ok(())
}

/// Whether the validator `me` has so much power that the others cannot go on.
fn no_block_without(me: Option<&Address>, state: &State) -> bool {
    let validators = &state.validators;
    me.and_then(|me| validators.get_by_address(me))
        .is_some_and(|(_, me)| {
            me.voting_power >= validators.total_voting_power() / 3
        })
}

/// What consensus needs of the last block: `Some(None)` if there is no block,
/// and `None` if the store lacks the commit.
fn last_commit(
    store: &Store,
    state: &State,
) -> Result<Option<Option<ExtendedCommit>>, Error> {
    let height = state.last_block_height;
    if height == 0 {
        return Ok(Some(None));
    }
    let extensions = state.consensus_params.vote_extensions_enabled(height);
    let commit = if extensions {
        store.extended_commit(height)?
    } else {
        store.seen_commit(height)?.map(Into::into)
    };
    Ok(commit.map(Some))
}

struct Running {
    job: JoinHandle<Result<(Tip, Option<Refused>), Error>>,
    /// Who sent the block and its successor.
    senders: [NodeId; 2],
}

/// Where the chain stands, between two blocks.
struct Tip {
    state: State,
    /// The successor of the last applied block. Its last commit was verified.
    proven: Option<Arc<Block>>,
}

impl Tip {
    /// Checks a block and applies it. Returns why, if a peer is to blame for
    /// a refusal. An error means that this node cannot go on.
    fn apply(
        mut self,
        store: &Store,
        executor: &Executor,
        first: &Downloaded,
        next: &Downloaded,
        check: Option<Check>,
    ) -> Result<(Self, Option<Refused>), Error> {
        let Downloaded { block, commit } = first;
        let height = block.header.height;
        let state = &self.state;
        let extensions = state.consensus_params.vote_extensions_enabled(height);
        if commit.is_some() != extensions {
            let refused = Refused {
                by_next: false,
                reason: "extended commit missing, or not wanted".into(),
            };
            return Ok((self, Some(refused)));
        }
        let check = check.filter(|check| check.by == state.validators.hash());
        let decided = match check.and_then(|c| c.result.blocking_recv().ok()) {
            Some(decided) => decided,
            None => {
                let (chain_id, by) = (&state.chain_id, &state.validators);
                match decide(chain_id, by, first, next) {
                    Ok(decided) => decided,
                    Err(refused) => return Ok((self, Some(refused))),
                }
            }
        };
        // Over two thirds signed every byte of this block, so from here on a
        // refusal means that our own state or application is wrong. The block
        // may have been fetched again since it proved the last one.
        let proven = self.proven.as_ref();
        let known = proven.is_some_and(|proven| Arc::ptr_eq(proven, block));
        executor.validate(&self.state, block, !known)?;
        let seen = commit
            .clone()
            .unwrap_or_else(|| next.block.last_commit.clone().into());
        store.save_block(block, &decided.parts, &seen, extensions)?;
        self.state = executor.apply(&self.state, decided.id, block.clone())?;
        self.proven = Some(next.block.clone());
        Ok((self, None))
    }
}

type Questions = mpsc::Sender<(Arc<Peer>, Question)>;

struct Follower {
    /// Connected, and not dropped by us.
    peers: BTreeMap<NodeId, Arc<Peer>>,
    scheduler: Scheduler<NodeId, Arc<Downloaded>>,
    questions: Questions,
}

impl Follower {
    fn on_event(
        &mut self,
        now: Duration,
        event: PeerEvent,
    ) -> Vec<Action<NodeId>> {
        match event {
            PeerEvent::Up(peer) => {
                ask_store(&self.questions, &peer, Question::Status);
                self.peers.insert(peer.id(), peer);
                Vec::new()
            }
            PeerEvent::Down { peer, .. } => {
                self.peers.remove(&peer.id());
                self.scheduler.peer_removed(now, &peer.id())
            }
            // What a dropped peer sent before its connection closed.
            PeerEvent::Message { peer, .. }
                if !self.peers.contains_key(&peer.id()) =>
            {
                Vec::new()
            }
            PeerEvent::Message { peer, bytes, .. } => {
                self.on_message(now, &peer, bytes).unwrap_or_else(|err| {
                    peer.stop_for_error(err);
                    self.peers.remove(&peer.id());
                    self.scheduler.peer_removed(now, &peer.id())
                })
            }
        }
    }

    fn on_message(
        &mut self,
        now: Duration,
        peer: &Arc<Peer>,
        bytes: Bytes,
    ) -> Result<Vec<Action<NodeId>>, BoxError> {
        let (id, size) = (peer.id(), bytes.len());
        if let Some(height) = block_height(&bytes)? {
            if !self.scheduler.expects(&id, height) {
                return Ok(self.scheduler.unexpected(now, &id, height));
            }
        }
        Ok(match Message::decode(bytes)? {
            Message::BlockRequest(height) => {
                ask_store(&self.questions, peer, Question::Block(height));
                Vec::new()
            }
            Message::StatusRequest => {
                ask_store(&self.questions, peer, Question::Status);
                Vec::new()
            }
            Message::Status { base, height } => {
                // Without consensus gossip, only this tells the mempool how far
                // the peer is.
                peer.set_height(height);
                self.scheduler.status(now, id, base, height)
            }
            Message::NoBlock(height) => {
                self.scheduler.no_block(now, &id, height)
            }
            Message::Block(block, commit) => {
                let height = block.header.height;
                let block = Arc::new(Downloaded {
                    block: Arc::new(*block),
                    commit,
                });
                self.scheduler.block(now, &id, height, size, block)
            }
        })
    }

    fn carry_out(&mut self, actions: Vec<Action<NodeId>>) {
        for action in actions {
            match action {
                // If the queue is full, the request expires and is made again.
                Action::Request { peer, height } => {
                    if let Some(peer) = self.peers.get(&peer) {
                        peer.try_send(
                            CHANNEL.id,
                            Message::BlockRequest(height).encode(),
                        );
                    }
                }
                Action::Disconnect { peer, reason } => {
                    if let Some(peer) = self.peers.remove(&peer) {
                        peer.stop_for_error(reason.to_string());
                    }
                }
            }
        }
    }
}

/// After the hand-over. Blocks that we had asked for may still arrive.
fn only_answer(questions: &Questions, event: PeerEvent) {
    let (peer, question) = match event {
        PeerEvent::Up(peer) => (peer, Question::Status),
        PeerEvent::Down { .. } => return,
        PeerEvent::Message { peer, bytes, .. } => {
            let question = match block_height(&bytes) {
                Ok(Some(_)) => return,
                Ok(None) => Message::decode(bytes),
                Err(err) => return peer.stop_for_error(err),
            };
            match question {
                Ok(Message::BlockRequest(height)) => {
                    (peer, Question::Block(height))
                }
                Ok(Message::StatusRequest) => (peer, Question::Status),
                Ok(_) => return,
                Err(err) => return peer.stop_for_error(err),
            }
        }
    };
    ask_store(questions, &peer, question);
}

fn ask_store(questions: &Questions, peer: &Arc<Peer>, question: Question) {
    if questions.try_send((peer.clone(), question)).is_err() {
        tracing::debug!(peer = %peer.id(), "too many questions, dropped one");
    }
}

fn answer_all(store: &Store, mut queue: mpsc::Receiver<(Arc<Peer>, Question)>) {
    while let Some((peer, question)) = queue.blocking_recv() {
        if !peer.is_running() {
            continue;
        }
        match answer(store, question) {
            Ok(message) => {
                peer.try_send(CHANNEL.id, message.encode());
            }
            Err(err) => {
                tracing::error!(%err, "could not read a block for a peer")
            }
        }
    }
}

pub(crate) fn answer(
    store: &Store,
    question: Question,
) -> Result<Message, Error> {
    Ok(match question {
        Question::Status => Message::Status {
            base: store.base()?,
            height: store.height()?,
        },
        Question::Block(height) => match store.block(height)? {
            Some(block) => {
                Message::Block(Box::new(block), store.extended_commit(height)?)
            }
            None => Message::NoBlock(height),
        },
    })
}

fn wall_clock() -> i128 {
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default();
    now.as_nanos() as i128
}
