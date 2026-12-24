//! Follows a chain over real connections on this machine.

use std::path::Path;
use std::sync::Arc;
use std::time::Duration;

use ed25519_consensus::SigningKey;
use nibiru_bft::{EvidencePool, TxLimits, TxPool, TxPoolGuard};
use nibiru_bft_crypto::PrivateKey;
use nibiru_bft_p2p::{
    NetAddress, NodeId, NodeInfo, PeerEvent, Switch, SwitchBuilder, SwitchConfig,
};
use nibiru_bft_state::{genesis_state, init_chain_state, Executor, Store};
use nibiru_bft_types::proto::{abci::*, crypto};
use nibiru_bft_types::{Validator, *};
use nibiru_node_abci::Application;
use tokio::sync::{mpsc::Receiver, oneshot};
use tokio::time::{sleep, timeout};

use crate::ahead::{decide, Ahead};
use crate::follow::{answer, Downloaded, Question};
use crate::message::Message;
use crate::{catch_up, follow, CHANNEL};

/// Its app hash is the hash of the last block. The validator's power changes
/// at every seventh block.
struct App;

pub type AppResult<T> = std::result::Result<T, nibiru_node_types::Error>;

impl Application for App {
    fn info(&self, _: RequestInfo) -> AppResult<ResponseInfo> {
        unimplemented!()
    }
    fn query(&self, _: RequestQuery) -> AppResult<ResponseQuery> {
        unimplemented!()
    }
    fn check_tx(&self, _: RequestCheckTx) -> AppResult<ResponseCheckTx> {
        unimplemented!()
    }
    fn init_chain(&self, _: RequestInitChain) -> AppResult<ResponseInitChain> {
        unimplemented!()
    }
    fn finalize_block(
        &self,
        block: RequestFinalizeBlock,
    ) -> AppResult<ResponseFinalizeBlock> {
        let power = ValidatorUpdate {
            pub_key: Some(crypto::PublicKey {
                sum: Some(crypto::public_key::Sum::Ed25519(
                    signer().verification_key().to_bytes().to_vec().into(),
                )),
            }),
            power: block.height,
        };
        let changes = block.height % 7 == 0;
        Ok(ResponseFinalizeBlock {
            tx_results: vec![Default::default(); block.txs.len()],
            validator_updates: changes.then_some(power).into_iter().collect(),
            app_hash: block.hash,
            ..Default::default()
        })
    }
    fn commit(&self, _: RequestCommit) -> AppResult<ResponseCommit> {
        Ok(Default::default())
    }
}

fn signer() -> SigningKey {
    SigningKey::from([1; 32])
}

pub struct Empty;

impl TxPool for Empty {
    fn lock(&self) -> Box<dyn TxPoolGuard + '_> {
        Box::new(Empty)
    }
    fn reap(&self, _: i64, _: i64) -> Vec<Bytes> {
        vec![]
    }
}

impl TxPoolGuard for Empty {
    fn update(
        &mut self,
        _: i64,
        _: &[Bytes],
        _: &[ExecTxResult],
        _: TxLimits,
    ) -> nibiru_bft::Result<()> {
        Ok(())
    }
}

impl EvidencePool for Empty {
    fn pending(&self, _: i64) -> (Vec<Evidence>, i64) {
        (vec![], 0)
    }
    fn check(&self, _: &[Evidence]) -> nibiru_bft::Result<()> {
        Ok(())
    }
    fn update(&self, _: &State, _: &[Evidence]) {}
    fn report_conflicting_votes(&self, _: Vote, _: Vote) {}
}

/// A chain with one validator, and the node that stores it.
struct Chain {
    key: SigningKey,
    state: State,
    last_commit: Commit,
    store: Arc<Store>,
    executor: Arc<Executor>,
}

impl Chain {
    fn new(dir: &Path) -> Self {
        let key = signer();
        let validator =
            Validator::new(PublicKey(key.verification_key().to_bytes()), 10);
        let genesis = genesis_state(
            "chain".into(),
            Time::new(1_700_000_000, 0).unwrap(),
            1,
            ConsensusParams::default(),
            ValidatorSet::new(vec![validator]).unwrap(),
            Bytes::from_static(b"genesis"),
        );
        let state = init_chain_state(genesis, &Default::default()).unwrap();
        let store = Arc::new(Store::open(&dir.join("bft.redb")).unwrap());
        store.save_state(&state).unwrap();
        let empty = Arc::new(Empty);
        let executor = Executor::new(
            Arc::new(App),
            store.clone(),
            empty.clone(),
            empty,
            None,
        );
        Self {
            key,
            state,
            last_commit: Commit::default(),
            store,
            executor: Arc::new(executor),
        }
    }

    fn grow(&mut self) {
        let height = self.state.last_block_height + 1;
        let validator = self.state.validators.validators()[0].address.clone();
        let txs = vec![Bytes::from(vec![height as u8; 100_000])];
        let commit = self.last_commit.clone();
        let block = self
            .state
            .make_block(height, txs, commit, vec![], validator.clone())
            .unwrap();
        let parts = block.part_set();
        let id = BlockId {
            hash: block.hash(),
            parts: parts.header().clone(),
        };
        let mut vote = Vote {
            vote_type: VoteType::Precommit,
            height,
            round: 0,
            block_id: id.clone(),
            timestamp: Time::new(block.header.time.seconds() + 1, 0).unwrap(),
            validator_address: validator,
            validator_index: 0,
            signature: Bytes::new(),
            extension: Bytes::new(),
            extension_signature: Bytes::new(),
        };
        let signature = self
            .key
            .sign(&vote.sign_bytes(&self.state.chain_id))
            .to_bytes();
        vote.signature = Bytes::copy_from_slice(&signature);
        let signatures = vec![vote.commit_sig()];
        self.last_commit = Commit {
            height,
            round: 0,
            block_id: id.clone(),
            signatures,
        };
        let seen = self.last_commit.clone().into();
        self.store.save_block(&block, &parts, &seen, false).unwrap();
        self.state = self
            .executor
            .apply(&self.state, id, Arc::new(block))
            .unwrap();
    }
}

pub async fn start(
    persistent: Vec<NetAddress>,
) -> (Switch, NetAddress, Receiver<PeerEvent>) {
    let key = PrivateKey::generate();
    let id = NodeId::from(key.public());
    let info = NodeInfo::new(id, "chain", "test", "tcp://127.0.0.1:26656");
    let config = SwitchConfig {
        persistent,
        allow_duplicate_ip: true,
        ..Default::default()
    };
    let mut builder = SwitchBuilder::new(config, key, info);
    let events = builder.register(&[CHANNEL], 100).unwrap();
    let (switch, addr) = builder
        .start(Some(([127, 0, 0, 1], 0).into()))
        .await
        .unwrap();
    (switch, NetAddress::new(id, addr.unwrap()), events)
}

/// Serves blocks and asks for none. A forger changes a transaction, and ends
/// once it is disconnected.
async fn serve(mut events: Receiver<PeerEvent>, store: Arc<Store>, forge: bool) {
    while let Some(event) = events.recv().await {
        let (peer, question) = match event {
            PeerEvent::Up(peer) => (peer, Question::Status),
            PeerEvent::Down { .. } if forge => return,
            PeerEvent::Down { .. } => continue,
            PeerEvent::Message { peer, bytes, .. } => {
                match Message::decode(bytes).unwrap() {
                    Message::BlockRequest(height) => {
                        (peer, Question::Block(height))
                    }
                    Message::StatusRequest => (peer, Question::Status),
                    _ => continue,
                }
            }
        };
        let mut message = answer(&store, question).unwrap();
        if let (true, Message::Block(block, _)) = (forge, &mut message) {
            block.txs[0] = Bytes::from_static(b"forged");
            block.header.data_hash = txs_hash(&block.txs);
        }
        peer.send(CHANNEL.id, message.encode()).await;
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn catches_up_past_a_forger_and_then_follows() {
    let dirs = [tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap()];
    let mut source = Chain::new(dirs[0].path());
    (0..60).for_each(|_| source.grow());

    let (_forger, forger_addr, events) = start(vec![]).await;
    let forging = tokio::spawn(serve(events, source.store.clone(), true));
    let (_honest, honest_addr, events) = start(vec![]).await;
    tokio::spawn(serve(events, source.store.clone(), false));

    let node = Chain::new(dirs[1].path());
    let (switch, _, events) = start(vec![forger_addr]).await;
    let run = follow(
        events,
        switch.clone(),
        node.store.clone(),
        node.executor,
        node.state,
        Arc::default(),
    );
    let running = tokio::spawn(run);

    let reach = |height| {
        let store = node.store.clone();
        async move {
            while store.state().unwrap().unwrap().last_block_height < height {
                sleep(Duration::from_millis(20)).await;
            }
        }
    };
    // Alone, so that it is sure to be asked.
    timeout(Duration::from_secs(20), forging)
        .await
        .expect("drops the forger")
        .unwrap();
    assert_eq!(node.store.height().unwrap(), 0);
    switch.dial(honest_addr).await.unwrap();
    timeout(Duration::from_secs(60), reach(59))
        .await
        .expect("catches up");
    for height in 61..=63 {
        source.grow();
        timeout(Duration::from_secs(20), reach(height - 1))
            .await
            .expect("follows");
    }
    for height in 1..=62 {
        assert_eq!(
            node.store.block(height).unwrap(),
            source.store.block(height).unwrap()
        );
        assert_eq!(
            node.store.seen_commit(height).unwrap(),
            source.store.commit(height).unwrap()
        );
    }
    switch.stop().await;
    running.await.unwrap().unwrap();
}

/// Checks run early only for validators that are decided, and a bad commit
/// gives no result.
#[tokio::test]
async fn checks_ahead_with_the_right_validators() {
    let dir = tempfile::tempdir().unwrap();
    let mut chain = Chain::new(dir.path());
    (0..5).for_each(|_| chain.grow());
    let mut ahead = Ahead::new(&chain.state);
    // Block 7 changes the validators from block 9 on.
    (5..12).for_each(|_| chain.grow());
    let load = |height| {
        let block = chain.store.block(height).unwrap().unwrap();
        Arc::new(Downloaded {
            block: Arc::new(block),
            commit: None,
        })
    };
    let blocks: Vec<_> = (6..=12).map(load).collect();
    for pair in blocks.windows(2) {
        ahead.start(&pair[0], &pair[1]);
    }
    for pair in blocks.windows(2) {
        let height = pair[0].block.header.height;
        match ahead.take(&pair[0], &pair[1]) {
            Some(check) => {
                let decided = check.result.await.unwrap();
                assert_eq!(decided.id.hash, pair[0].block.hash());
                assert!(height < 9);
            }
            None => assert!(height >= 9),
        }
    }

    // The same blocks from another peer are other blocks.
    ahead.start(&blocks[0], &blocks[1]);
    assert!(ahead.take(&load(6), &blocks[1]).is_none());

    // Now the new validators are known. Block 12 does not prove block 10.
    ahead.applied(&chain.state);
    ahead.start(&blocks[3], &blocks[4]);
    ahead.start(&blocks[4], &blocks[6]);
    let good = ahead.take(&blocks[3], &blocks[4]).unwrap();
    assert!(good.result.await.is_ok());
    let bad = ahead.take(&blocks[4], &blocks[6]).unwrap();
    assert!(bad.result.await.is_err());

    let blame = |first: &Downloaded, next: &Downloaded| {
        let (id, by) = (&chain.state.chain_id, &chain.state.validators);
        decide(id, by, first, next)
            .err()
            .map(|refused| refused.by_next)
    };
    let forge = |block: &Downloaded, change: &dyn Fn(&mut Block)| {
        let mut forged = Block::clone(&block.block);
        change(&mut forged);
        Downloaded {
            block: Arc::new(forged),
            commit: None,
        }
    };
    // Heights 9 and 10.
    let (first, next) = (&blocks[3], &blocks[4]);
    assert_eq!(blame(first, next), None);
    let other_time = |b: &mut Block| b.header.time = Time::new(1, 0).unwrap();
    assert_eq!(blame(&forge(first, &other_time), next), Some(false));
    let unsigned = |b: &mut Block| b.last_commit.signatures.clear();
    assert_eq!(blame(first, &forge(next, &unsigned)), Some(true));
}

/// Waits for a message that `wanted` accepts.
async fn receive(
    events: &mut Receiver<PeerEvent>,
    wanted: impl Fn(&Message) -> bool,
) -> Message {
    let next = async {
        loop {
            let event = events.recv().await.expect("connected");
            if let PeerEvent::Message { bytes, .. } = event {
                let message = Message::decode(bytes).unwrap();
                if wanted(&message) {
                    return message;
                }
            }
        }
    };
    timeout(Duration::from_secs(20), next)
        .await
        .expect("a message")
}

#[tokio::test(flavor = "multi_thread")]
async fn hands_over_at_the_tip_and_still_answers() {
    let dirs = [tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap()];
    let mut source = Chain::new(dirs[0].path());
    (0..30).for_each(|_| source.grow());
    let (_honest, honest_addr, events) = start(vec![]).await;
    tokio::spawn(serve(events, source.store.clone(), false));

    let node = Chain::new(dirs[1].path());
    let (switch, addr, events) = start(vec![honest_addr]).await;
    let (synced, at_tip) = oneshot::channel();
    let running = tokio::spawn(catch_up(
        events,
        switch.clone(),
        node.store.clone(),
        node.executor,
        node.state,
        Some(Bytes::from_static(b"not a validator")),
        synced,
    ));
    let synced = timeout(Duration::from_secs(30), at_tip);
    let synced = synced.await.expect("reaches the tip").unwrap();
    // Block 30 has no successor to prove it.
    assert_eq!(synced.state.last_block_height, 29);
    assert_eq!(Some(&synced.state), node.store.state().unwrap().as_ref());
    let commit = source.store.commit(29).unwrap().unwrap();
    assert_eq!(synced.last_commit, Some(commit.into()));

    // Blocks are up to consensus now.
    source.grow();
    let (asker, _, mut answers) = start(vec![]).await;
    asker.dial(addr).await.unwrap();
    let peer = asker.peer(&addr.id).unwrap();
    // As if we had asked for it before the hand-over.
    let late = answer(&source.store, Question::Block(30)).unwrap();
    for message in [late, Message::StatusRequest, Message::BlockRequest(7)] {
        assert!(peer.send(CHANNEL.id, message.encode()).await);
    }
    let block = receive(&mut answers, |m| matches!(m, Message::Block(..)));
    let Message::Block(block, None) = block.await else {
        panic!("no block, or with an extended commit")
    };
    assert_eq!(Some(*block), source.store.block(7).unwrap());
    assert!(peer.is_running());
    sleep(Duration::from_secs(2)).await;
    assert_eq!(node.store.height().unwrap(), 29);

    switch.stop().await;
    running.await.unwrap().unwrap();
}

#[tokio::test(flavor = "multi_thread")]
async fn does_not_wait_for_peers_that_cannot_go_on_alone() {
    let dir = tempfile::tempdir().unwrap();
    let mut node = Chain::new(dir.path());
    (0..3).for_each(|_| node.grow());
    let me = node.state.validators.validators()[0].address.clone();
    let (switch, _, events) = start(vec![]).await;
    let (synced, at_tip) = oneshot::channel();
    let running = tokio::spawn(catch_up(
        events,
        switch.clone(),
        node.store,
        node.executor,
        node.state.clone(),
        Some(me),
        synced,
    ));
    let synced = timeout(Duration::from_secs(20), at_tip);
    let synced = synced.await.expect("hands over").unwrap();
    assert_eq!(synced.state, node.state);
    assert_eq!(synced.last_commit, Some(node.last_commit.into()));
    switch.stop().await;
    running.await.unwrap().unwrap();
}
