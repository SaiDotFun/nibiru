//! Consensus between nodes: `bft/consensus/reactor.go` on the switch.
//!
//! One loop reads what peers send. Each peer has a task, which sends it
//! the block parts and votes it lacks and tells it which votes reached +2/3. It
//! ends with the connection.

use std::collections::HashMap;
use std::result::Result;
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::Duration;

use nibiru_bft_consensus::{
    Event, Input, PeerId, Reject, RoundState, Step, VoteSet,
};
use nibiru_bft_p2p::{ChannelDescriptor, Peer, PeerEvent, Switch};
use nibiru_bft_state::{Result as StoreResult, Store};
use nibiru_bft_types::*;
use tokio::sync::{mpsc, oneshot, watch};
use tokio::task::spawn_blocking;
use tokio::time::sleep;
use tracing::{debug, error};

use crate::driver::now;
use crate::{
    Inbox, Listener, Message, MessageError, NewRoundStep, PeerState, Votes,
    DATA_CHANNEL, MAX_MESSAGE_SIZE, STATE_CHANNEL, VOTE_CHANNEL,
    VOTE_SET_BITS_CHANNEL,
};

/// Events that wait for the reactor. Pass it to `SwitchBuilder::register`
/// with [`CHANNELS`]. Each may hold a message of [`MAX_MESSAGE_SIZE`], and
/// `PEER_QUEUE` buffers behind it, so it is short.
pub const EVENT_QUEUE: usize = 100;

pub const CHANNELS: [ChannelDescriptor; 4] = [
    channel(STATE_CHANNEL, 6, 100),
    channel(DATA_CHANNEL, 10, 100),
    channel(VOTE_CHANNEL, 7, 100),
    channel(VOTE_SET_BITS_CHANNEL, 1, 2),
];

const fn channel(id: u8, priority: u32, send_queue: usize) -> ChannelDescriptor {
    ChannelDescriptor {
        id,
        priority,
        send_queue,
        max_message: MAX_MESSAGE_SIZE,
    }
}

/// Useful votes, or useful parts, that make a peer a good one.
const GOOD_PEER: u32 = 10_000;

#[derive(Clone, Copy, Debug)]
pub struct GossipConfig {
    /// `peer_gossip_sleep_duration`: how long to wait when a peer needs
    /// nothing, unless we hear something new first.
    pub gossip_sleep: Duration,
    /// `peer_query_maj23_sleep_duration`.
    pub maj23_sleep: Duration,
}

impl Default for GossipConfig {
    fn default() -> Self {
        Self {
            gossip_sleep: Duration::from_millis(100),
            maj23_sleep: Duration::from_secs(2),
        }
    }
}

/// A connected peer and what we know it has.
struct Known {
    peer: Arc<Peer>,
    state: Mutex<PeerState>,
    /// Changes when the peer may need something new.
    news: watch::Sender<()>,
    votes: AtomicU32,
    parts: AtomicU32,
}

impl Known {
    fn state(&self) -> MutexGuard<'_, PeerState> {
        lock(&self.state)
    }

    async fn send(&self, channel: u8, message: Message) -> bool {
        self.peer.send(channel, message.encode()).await
    }
}

struct Inner {
    config: GossipConfig,
    initial_height: i64,
    switch: Switch,
    store: Arc<Store>,
    /// The switch limits how many there are.
    peers: Mutex<HashMap<PeerId, Arc<Known>>>,
}

/// Clones share one reactor.
#[derive(Clone)]
pub struct Reactor(Arc<Inner>);

impl Reactor {
    pub fn new(
        config: GossipConfig,
        initial_height: i64,
        switch: Switch,
        store: Arc<Store>,
    ) -> Self {
        let peers = Mutex::default();
        Self(Arc::new(Inner {
            config,
            initial_height,
            switch,
            store,
            peers,
        }))
    }

    /// What we know about each peer, for RPC.
    pub fn peer_states(&self) -> Vec<(PeerId, PeerState)> {
        let peers = lock(&self.0.peers);
        peers
            .iter()
            .map(|(id, known)| (id.clone(), known.state().clone()))
            .collect()
    }

    /// Tells peers what the consensus thread did. Goes into
    /// [`crate::Parts::listener`].
    pub fn listener(&self) -> Listener {
        let reactor = self.clone();
        Box::new(move |rs, event| reactor.heard(rs, event))
    }

    fn heard(&self, rs: &RoundState, event: &Event) {
        let broadcast =
            |m: Message| self.0.switch.broadcast(STATE_CHANNEL, m.encode());
        match event {
            Event::NewRoundStep { .. } => broadcast(round_step(rs)),
            Event::ValidBlock { .. } => {
                if let Some(parts) = &rs.proposal_block_parts {
                    broadcast(Message::NewValidBlock {
                        height: rs.height,
                        round: rs.round,
                        header: parts.header().clone(),
                        parts: parts.bit_array(),
                        is_commit: rs.step == Step::Commit,
                    });
                }
            }
            Event::VoteAdded { vote, peer } => {
                broadcast(Message::HasVote {
                    height: vote.height,
                    round: vote.round,
                    vote_type: vote.vote_type,
                    index: vote.validator_index,
                });
                self.useful(peer, |known| &known.votes);
            }
            Event::PartAdded { peer, .. } => {
                self.useful(peer, |known| &known.parts)
            }
            // An honest node sends neither.
            Event::Rejected {
                peer: Some(id),
                reason: reason @ (Reject::PeerMaj23 | Reject::TooManyParts),
            } => {
                if let Some(known) = self.known(id) {
                    known.peer.stop_for_error(reason.clone());
                }
            }
            _ => {}
        }
    }

    fn known(&self, id: &str) -> Option<Arc<Known>> {
        lock(&self.0.peers).get(id).cloned()
    }

    fn useful(
        &self,
        peer: &Option<PeerId>,
        count: impl Fn(&Known) -> &AtomicU32,
    ) {
        let Some(known) = peer.as_ref().and_then(|id| self.known(id)) else {
            return;
        };
        let before = count(&known).fetch_add(1, Ordering::Relaxed);
        if before.wrapping_add(1) % GOOD_PEER == 0 {
            self.0.switch.mark_good(&known.peer.id());
        }
    }

    /// Reads `events` until the switch or the consensus thread ends. `start`
    /// brings the inbox once block sync is done. Until then this only keeps
    /// track of where peers are.
    pub async fn run(
        self,
        mut events: mpsc::Receiver<PeerEvent>,
        start: oneshot::Receiver<Inbox>,
    ) {
        tokio::pin!(start);
        let inbox = loop {
            tokio::select! {
                inbox = &mut start => match inbox {
                    Ok(inbox) => break inbox,
                    Err(_) => return,
                },
                event = events.recv() => match event {
                    Some(event) => { self.event(event, None).await; }
                    None => return,
                },
            }
        };
        let known: Vec<_> = lock(&self.0.peers).values().cloned().collect();
        for known in known {
            self.gossip(known, &inbox.state);
        }
        while let Some(event) = events.recv().await {
            if !self.event(event, Some(&inbox)).await {
                return;
            }
        }
    }

    /// Whether to go on. Waits only for the consensus thread, never for a peer.
    async fn event(&self, event: PeerEvent, inbox: Option<&Inbox>) -> bool {
        match event {
            PeerEvent::Up(peer) => {
                let known = Arc::new(Known {
                    peer: peer.clone(),
                    state: Mutex::default(),
                    news: watch::Sender::new(()),
                    votes: AtomicU32::new(0),
                    parts: AtomicU32::new(0),
                });
                lock(&self.0.peers).insert(peer.id().to_string(), known.clone());
                if let Some(inbox) = inbox {
                    self.gossip(known, &inbox.state);
                }
                true
            }
            PeerEvent::Down { peer, .. } => {
                lock(&self.0.peers).remove(&peer.id().to_string());
                true
            }
            PeerEvent::Message {
                peer,
                channel,
                bytes,
            } => {
                let id = peer.id().to_string();
                let Some(known) = self.known(&id) else {
                    return true;
                };
                match self.receive(&known, id, channel, bytes, inbox) {
                    Ok(Some(input)) => match inbox {
                        Some(inbox) => inbox.peers.send(input).await.is_ok(),
                        None => true,
                    },
                    Ok(None) => true,
                    Err(e) => {
                        debug!(peer = %peer.id(), channel, "bad consensus message: {e}");
                        peer.stop_for_error(e);
                        true
                    }
                }
            }
        }
    }

    /// Notes what the message says about the peer, and returns what the
    /// consensus thread should hear. An error disconnects the peer.
    fn receive(
        &self,
        known: &Known,
        id: PeerId,
        channel: u8,
        bytes: Bytes,
        inbox: Option<&Inbox>,
    ) -> Result<Option<Input>, MessageError> {
        let message = Message::decode(bytes)?;
        let rs = inbox.map(|inbox| inbox.state.borrow().clone());
        let peer = Some(id.clone());
        let mut state = known.state();
        match (channel, message, rs) {
            (STATE_CHANNEL, Message::NewRoundStep(m), _) => {
                m.validate_height(self.0.initial_height)?;
                state.new_round_step(&m);
                // Not the message's height: it may be an old step.
                known.peer.set_height(state.height);
                known.news.send_replace(());
            }
            (
                STATE_CHANNEL,
                Message::NewValidBlock {
                    height,
                    round,
                    header,
                    parts,
                    is_commit,
                },
                _,
            ) => {
                state.new_valid_block(height, round, header, parts, is_commit);
                known.news.send_replace(());
            }
            (
                STATE_CHANNEL,
                Message::HasVote {
                    height,
                    round,
                    vote_type,
                    index,
                },
                _,
            ) => {
                state.set_has_vote(height, round, vote_type, index);
            }
            (
                STATE_CHANNEL,
                Message::VoteSetMaj23 {
                    height,
                    round,
                    vote_type,
                    block_id,
                },
                Some(rs),
            ) if rs.height == height => {
                if let Some(set) = vote_set(&rs, round, vote_type) {
                    let votes = bits_for(set, &block_id);
                    let block_id = block_id.clone();
                    let answer = Message::VoteSetBits {
                        height,
                        round,
                        vote_type,
                        block_id,
                        votes,
                    };
                    known.peer.try_send(VOTE_SET_BITS_CHANNEL, answer.encode());
                }
                return Ok(Some(Input::PeerMaj23 {
                    height,
                    round,
                    vote_type,
                    block_id,
                    peer: id,
                }));
            }
            (DATA_CHANNEL, Message::Proposal(proposal), Some(_)) => {
                // The state machine applies the chain's own limit. This one
                // bounds the array of parts.
                proposal.validate_block_size(-1)?;
                state.set_has_proposal(&proposal);
                return Ok(Some(Input::Proposal { proposal, peer }));
            }
            (
                DATA_CHANNEL,
                Message::ProposalPol {
                    height,
                    pol_round,
                    votes,
                },
                Some(_),
            ) => {
                state.proposal_pol(height, pol_round, votes);
            }
            (
                DATA_CHANNEL,
                Message::BlockPart {
                    height,
                    round,
                    part,
                },
                Some(_),
            ) => {
                state.set_has_part(height, round, part.index);
                return Ok(Some(Input::BlockPart {
                    height,
                    round,
                    part,
                    peer,
                }));
            }
            (VOTE_CHANNEL, Message::Vote(vote), Some(rs)) => {
                state.ensure_votes(rs.height, rs.validators.len());
                if let Some(last) = &rs.last_commit {
                    state.ensure_votes(rs.height - 1, last.votes().len());
                }
                state.set_has_vote(
                    vote.height,
                    vote.round,
                    vote.vote_type,
                    vote.validator_index,
                );
                return Ok(Some(Input::Vote { vote, peer }));
            }
            (
                VOTE_SET_BITS_CHANNEL,
                Message::VoteSetBits {
                    height,
                    round,
                    vote_type,
                    block_id,
                    votes,
                },
                Some(rs),
            ) => {
                let ours = (rs.height == height)
                    .then(|| vote_set(&rs, round, vote_type))
                    .flatten()
                    .map(|set| bits_for(set, &block_id));
                state.vote_set_bits(
                    height,
                    round,
                    vote_type,
                    &votes,
                    ours.as_ref(),
                );
                known.news.send_replace(());
            }
            // A kind that does not belong on the channel, or one that block
            // sync has no use for.
            _ => {}
        }
        Ok(None)
    }

    /// Starts the task of a peer.
    fn gossip(
        &self,
        known: Arc<Known>,
        state: &watch::Receiver<Arc<RoundState>>,
    ) {
        let first = {
            let (known, state) = (known.clone(), state.clone());
            async move {
                let step = round_step(&state.borrow());
                known.send(STATE_CHANNEL, step).await;
            }
        };
        let data = self.clone().gossip_data(known.clone(), state.clone());
        let votes = self.clone().gossip_votes(known.clone(), state.clone());
        let maj23 = self.clone().query_maj23(known.clone(), state.clone());
        self.0.switch.spawn(async move {
            tokio::select! {
                () = known.peer.closed() => {}
                // Each of these runs until the consensus thread ends.
                _ = async {
                    first.await;
                    tokio::join!(data, votes, maj23)
                } => {}
            }
        });
    }

    async fn gossip_data(
        self,
        known: Arc<Known>,
        mut state: watch::Receiver<Arc<RoundState>>,
    ) {
        let mut news = known.news.subscribe();
        while known.peer.is_running() {
            news.borrow_and_update();
            let rs = state.borrow_and_update().clone();
            if !self.send_data(&known, &rs).await
                && !self.idle(&mut state, &mut news).await
            {
                return;
            }
        }
    }

    /// Waits for news. `false` once the consensus thread has ended.
    async fn idle(
        &self,
        state: &mut watch::Receiver<Arc<RoundState>>,
        news: &mut watch::Receiver<()>,
    ) -> bool {
        tokio::select! {
            changed = state.changed() => changed.is_ok(),
            Ok(()) = news.changed() => true,
            () = sleep(self.0.config.gossip_sleep) => true,
        }
    }

    /// Sends one part or proposal. `false` if there was nothing to send.
    async fn send_data(&self, known: &Known, rs: &RoundState) -> bool {
        let (picked, height, round) = {
            let state = known.state();
            (pick_part(rs, &state), state.height, state.round)
        };
        if let Some(part) = picked {
            let index = part.index;
            // Our height and round tell the peer that the part is for them.
            let part = Part::clone(&part);
            let message = Message::BlockPart {
                height: rs.height,
                round: rs.round,
                part,
            };
            let sent = known.send(DATA_CHANNEL, message).await;
            if sent {
                known.state().set_has_part(height, round, index);
            }
            return sent;
        }
        if 0 < height && height < rs.height {
            return match self.send_stored_part(known, height).await {
                Ok(sent) => sent,
                Err(e) => {
                    error!(height, "cannot read a block for a peer: {e}");
                    false
                }
            };
        }
        let Some(proposal) = rs.proposal.as_ref() else {
            return false;
        };
        if (height, round) != (rs.height, rs.round) || known.state().proposal {
            return false;
        }
        if !known
            .send(DATA_CHANNEL, Message::Proposal(Proposal::clone(proposal)))
            .await
        {
            return false;
        }
        known.state().set_has_proposal(proposal);
        // The peer must get the proposal first.
        if let Some(pol) = rs.votes.prevotes(proposal.pol_round) {
            let message = Message::ProposalPol {
                height: rs.height,
                pol_round: proposal.pol_round,
                votes: bits(pol.votes()),
            };
            known.send(DATA_CHANNEL, message).await;
        }
        true
    }

    /// Reads the store without holding up other tasks.
    async fn stored<T: Send + 'static>(
        &self,
        read: impl FnOnce(&Store) -> StoreResult<Option<T>> + Send + 'static,
    ) -> StoreResult<Option<T>> {
        let store = self.0.store.clone();
        // The task fails only if the runtime is shutting down.
        spawn_blocking(move || read(&store))
            .await
            .unwrap_or(Ok(None))
    }

    /// For a peer that is behind: a part of the block it is deciding.
    async fn send_stored_part(
        &self,
        known: &Known,
        height: i64,
    ) -> StoreResult<bool> {
        // `None` below the first stored block, too.
        let Some(meta) = self.stored(move |store| store.meta(height)).await?
        else {
            return Ok(false);
        };
        let header = meta.block_id.parts;
        let (round, index) = {
            let mut state = known.state();
            if state.height != height {
                return Ok(true);
            }
            // The peer may have reached this height without telling us which
            // parts it collects.
            state.init_parts(&header);
            if state.parts_header != header {
                return Ok(false);
            }
            let missing =
                state.parts.as_ref().and_then(|parts| pick(&parts.not()));
            (state.round, missing)
        };
        let Some(index) = index else { return Ok(false) };
        let Some(part) =
            self.stored(move |store| store.part(height, index)).await?
        else {
            return Ok(false);
        };
        let sent = known
            .send(
                DATA_CHANNEL,
                Message::BlockPart {
                    height,
                    round,
                    part,
                },
            )
            .await;
        if sent {
            known.state().set_has_part(height, round, index);
        }
        Ok(sent)
    }

    async fn gossip_votes(
        self,
        known: Arc<Known>,
        mut state: watch::Receiver<Arc<RoundState>>,
    ) {
        // The commit last read from the store.
        let mut stored: Option<ExtendedCommit> = None;
        let mut news = known.news.subscribe();
        while known.peer.is_running() {
            news.borrow_and_update();
            let rs = state.borrow_and_update().clone();
            let height = known.state().height;
            if 0 < height && height <= rs.height - 2 {
                if stored.as_ref().is_none_or(|commit| commit.height != height) {
                    stored = self
                        .stored(move |store| stored_commit(store, height))
                        .await
                        .unwrap_or_else(|e| {
                            error!(
                                height,
                                "cannot read a commit for a peer: {e}"
                            );
                            None
                        });
                }
            } else {
                stored = None;
            }
            let vote = pick_vote(&rs, stored.as_ref(), &mut known.state());
            let sent = match vote {
                Some(vote) => {
                    let sent = known
                        .send(VOTE_CHANNEL, Message::Vote(Vote::clone(&vote)))
                        .await;
                    if sent {
                        let Vote {
                            height,
                            round,
                            vote_type,
                            validator_index,
                            ..
                        } = *vote;
                        known.state().set_has_vote(
                            height,
                            round,
                            vote_type,
                            validator_index,
                        );
                    }
                    sent
                }
                None => false,
            };
            if !sent && !self.idle(&mut state, &mut news).await {
                return;
            }
        }
    }

    /// Tells the peer which votes reached +2/3 here. It answers with the votes
    /// it has for that block, so we send those that it only seemed to have.
    async fn query_maj23(
        self,
        known: Arc<Known>,
        state: watch::Receiver<Arc<RoundState>>,
    ) {
        use VoteType::{Precommit, Prevote};
        let pause = self.0.config.maj23_sleep;
        while known.peer.is_running() && state.has_changed().is_ok() {
            for (vote_type, pol) in
                [(Prevote, false), (Precommit, false), (Prevote, true)]
            {
                let rs = state.borrow().clone();
                let (height, round) = {
                    let state = known.state();
                    (
                        state.height,
                        if pol { state.pol_round } else { state.round },
                    )
                };
                if rs.height != height {
                    continue;
                }
                let maj23 =
                    vote_set(&rs, round, vote_type).and_then(VoteSet::maj23);
                if let Some(block_id) = maj23.cloned() {
                    let message = Message::VoteSetMaj23 {
                        height,
                        round,
                        vote_type,
                        block_id,
                    };
                    known.peer.try_send(STATE_CHANNEL, message.encode());
                    sleep(pause).await;
                }
            }
            let (height, catching_up) = {
                let state = known.state();
                (state.height, state.catchup_commit_round != -1)
            };
            if catching_up && height > 0 {
                let commit =
                    self.stored(move |store| known_commit(store, height)).await;
                if let Ok(Some(commit)) = commit {
                    let message = Message::VoteSetMaj23 {
                        height,
                        round: commit.round,
                        vote_type: Precommit,
                        block_id: commit.block_id,
                    };
                    known.peer.try_send(STATE_CHANNEL, message.encode());
                    sleep(pause).await;
                }
            }
            sleep(pause).await;
        }
    }
}

/// The commit of an older block, with vote extensions if they were on.
fn stored_commit(
    store: &Store,
    height: i64,
) -> StoreResult<Option<ExtendedCommit>> {
    let extensions = store
        .consensus_params(height)?
        .is_some_and(|params| params.vote_extensions_enabled(height));
    if extensions {
        return store.extended_commit(height);
    }
    Ok(store.commit(height)?.map(ExtendedCommit::from))
}

/// The commit that this node knows for `height`.
fn known_commit(store: &Store, height: i64) -> StoreResult<Option<Commit>> {
    if store.height()? == height {
        store.seen_commit(height)
    } else {
        store.commit(height)
    }
}

fn round_step(rs: &RoundState) -> Message {
    let since = now().unix_nanos() - rs.start_time.unix_nanos();
    Message::NewRoundStep(NewRoundStep {
        height: rs.height,
        round: rs.round,
        step: rs.step,
        seconds_since_start: (since / 1_000_000_000) as i64,
        last_commit_round: rs.last_commit.as_ref().map_or(-1, VoteSet::round),
    })
}

/// A part that the peer lacks, of the block we both collect.
fn pick_part(rs: &RoundState, peer: &PeerState) -> Option<Arc<Part>> {
    let ours = rs.proposal_block_parts.as_ref()?;
    let has = peer
        .parts
        .as_ref()
        .filter(|_| *ours.header() == peer.parts_header)?;
    ours.part(pick(&ours.bit_array().sub(has))?).cloned()
}

/// The next vote for the peer, in the order that helps it most.
fn pick_vote(
    rs: &RoundState,
    stored: Option<&ExtendedCommit>,
    peer: &mut PeerState,
) -> Option<Arc<Vote>> {
    let rng = &mut rand::thread_rng();
    let behind = rs.height - peer.height;
    if behind == 1 && peer.height > 0 {
        return peer.pick_vote(Votes::Set(rs.last_commit.as_ref()?), rng);
    }
    if behind != 0 {
        let commit = stored.filter(|commit| commit.height == peer.height)?;
        return peer.pick_vote(Votes::Commit(commit), rng);
    }

    let step = peer.step;
    let last_commit = rs
        .last_commit
        .as_ref()
        .filter(|_| step == Some(Step::NewHeight));
    let reached = peer.round != -1 && peer.round <= rs.round;
    let pol = rs.votes.prevotes(peer.pol_round);
    let prevotes = rs.votes.prevotes(peer.round).filter(|_| reached);
    let precommits = rs.votes.precommits(peer.round).filter(|_| reached);
    [
        last_commit,
        pol.filter(|_| reached && step <= Some(Step::Propose)),
        prevotes.filter(|_| step <= Some(Step::PrevoteWait)),
        precommits.filter(|_| step <= Some(Step::PrecommitWait)),
        // A peer past those steps may still need them for its valid block.
        prevotes,
        pol,
    ]
    .into_iter()
    .flatten()
    .find_map(|set| peer.pick_vote(Votes::Set(set), rng))
}

fn vote_set(
    rs: &RoundState,
    round: i32,
    vote_type: VoteType,
) -> Option<&VoteSet> {
    match vote_type {
        VoteType::Prevote => rs.votes.prevotes(round),
        VoteType::Precommit => rs.votes.precommits(round),
    }
}

/// Who voted for the block.
fn bits_for(set: &VoteSet, block_id: &BlockId) -> BitArray {
    set.votes_for(block_id)
        .map_or_else(|| BitArray::new(set.votes().len()), bits)
}

fn bits(votes: &[Option<Arc<Vote>>]) -> BitArray {
    BitArray::from_fn(votes.len(), |i| votes[i].is_some())
}

fn pick(bits: &BitArray) -> Option<u32> {
    use rand::seq::IteratorRandom;
    bits.ones()
        .choose(&mut rand::thread_rng())
        .map(|i| i as u32)
}

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(PoisonError::into_inner)
}

#[cfg(test)]
#[path = "reactor_test.rs"]
pub(crate) mod tests;
