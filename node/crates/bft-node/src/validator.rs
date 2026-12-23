use std::env::consts::{ARCH, OS};
use std::fs::{File, TryLockError};
use std::future::pending;
use std::path::{Path, PathBuf};
use std::sync::atomic::Ordering;
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft::Signer;
use nibiru_bft_blocksync::Synced;
use nibiru_bft_consensus::{Event, Input, RoundState};
use nibiru_bft_mempool as mempool;
use nibiru_bft_p2p::{PeerEvent, Switch, SwitchBuilder};
use nibiru_bft_reactor::{
    Driver, GossipConfig, Inbox, Parts, Reactor, CHANNELS, EVENT_QUEUE,
};
use nibiru_bft_state::{Executor, Store};
use nibiru_bft_types::proto::abci::{RequestQuery, ResponseQuery};
use nibiru_bft_types::{Address, BlockIdFlag, Proposal, PublicKey, State, Vote};
use nibiru_bft_wal::{FileSigner, RemoteSigner};
use nibiru_node_abci::Application;
use rustix::fs::{fcntl_lock, FlockOperation};
use rustix::io::Errno;
use serde::Deserialize;
use tokio::runtime::Handle;
use tokio::sync::{mpsc, oneshot, watch};
use tokio::task::{spawn_blocking, JoinHandle};
use tokio::time::timeout;

use crate::config::duration;
use crate::metrics::Metrics;
use crate::node::or_stop;
use crate::rounds::Rounds;
use crate::{Config, Result};

const MAINNET: &str = "cataclysm-1";
/// Where an application that runs apart from this process names its chain.
const CHAIN_ID_PATH: &str = "/nibiru/startup/chain-id";
const CHAIN_ID_WAIT: Duration = Duration::from_secs(10);
/// The Go node locks this file in the data directory while it runs.
const GO_LOCK: &str = "blockstore.db/LOCK";
/// CometBFT's default for `db_backend`. Nibiru's `init` writes `pebbledb`.
pub(crate) const GO_BACKEND: &str = "goleveldb";
/// The databases whose lock on that file [`lock_out_go`] takes.
const KNOWN_BACKENDS: [&str; 3] = ["", GO_BACKEND, "pebbledb"];
/// Events of the mempool and evidence channels that wait for their reactor.
const QUEUE: usize = 100;

/// The `[consensus]` settings of `config.toml`.
#[derive(Clone, Debug, Deserialize)]
#[serde(default)]
pub struct Consensus {
    pub wal_file: PathBuf,
    #[serde(deserialize_with = "duration")]
    pub timeout_propose: Duration,
    #[serde(deserialize_with = "duration")]
    pub timeout_propose_delta: Duration,
    #[serde(deserialize_with = "duration")]
    pub timeout_prevote: Duration,
    #[serde(deserialize_with = "duration")]
    pub timeout_prevote_delta: Duration,
    #[serde(deserialize_with = "duration")]
    pub timeout_precommit: Duration,
    #[serde(deserialize_with = "duration")]
    pub timeout_precommit_delta: Duration,
    #[serde(deserialize_with = "duration")]
    pub timeout_commit: Duration,
    pub skip_timeout_commit: bool,
    pub create_empty_blocks: bool,
    #[serde(deserialize_with = "duration")]
    pub create_empty_blocks_interval: Duration,
    #[serde(deserialize_with = "duration")]
    pub peer_gossip_sleep_duration: Duration,
    #[serde(deserialize_with = "duration")]
    pub peer_query_maj23_sleep_duration: Duration,
    /// Refuse blocks whose time is this far ahead of our clock.
    #[serde(deserialize_with = "duration")]
    pub block_time_tolerance: Duration,
    /// Do not start if our key signed one of this many last blocks. 0 is off.
    pub double_sign_check_height: i64,
}

impl Default for Consensus {
    fn default() -> Self {
        let ms = Duration::from_millis;
        Self {
            wal_file: "data/cs.wal/wal".into(),
            timeout_propose: ms(3000),
            timeout_propose_delta: ms(500),
            timeout_prevote: ms(1000),
            timeout_prevote_delta: ms(500),
            timeout_precommit: ms(1000),
            timeout_precommit_delta: ms(500),
            timeout_commit: ms(1000),
            skip_timeout_commit: false,
            create_empty_blocks: true,
            create_empty_blocks_interval: ms(0),
            peer_gossip_sleep_duration: ms(100),
            peer_query_maj23_sleep_duration: ms(2000),
            block_time_tolerance: ms(60_000),
            double_sign_check_height: 0,
        }
    }
}

impl Consensus {
    fn machine(&self) -> nibiru_bft_consensus::Config {
        nibiru_bft_consensus::Config {
            timeout_propose: self.timeout_propose,
            timeout_propose_delta: self.timeout_propose_delta,
            timeout_prevote: self.timeout_prevote,
            timeout_prevote_delta: self.timeout_prevote_delta,
            timeout_precommit: self.timeout_precommit,
            timeout_precommit_delta: self.timeout_precommit_delta,
            timeout_commit: self.timeout_commit,
            skip_timeout_commit: self.skip_timeout_commit,
            create_empty_blocks: self.create_empty_blocks,
            create_empty_blocks_interval: self.create_empty_blocks_interval,
        }
    }

    fn waits_for_txs(&self) -> bool {
        !self.create_empty_blocks || !self.create_empty_blocks_interval.is_zero()
    }
}

/// The `[mempool]` settings of `config.toml`.
#[derive(Clone, Debug, Deserialize)]
#[serde(default)]
pub struct Mempool {
    pub recheck: bool,
    #[serde(deserialize_with = "duration")]
    pub recheck_timeout: Duration,
    pub broadcast: bool,
    pub size: usize,
    pub max_txs_bytes: usize,
    pub cache_size: usize,
    #[serde(rename = "keep-invalid-txs-in-cache")]
    pub keep_invalid_txs_in_cache: bool,
    pub max_tx_bytes: usize,
    /// How many peers get our transactions at a time. 0 is no limit.
    #[serde(rename = "experimental_max_gossip_connections_to_persistent_peers")]
    pub max_gossip_persistent: usize,
    #[serde(
        rename = "experimental_max_gossip_connections_to_non_persistent_peers"
    )]
    pub max_gossip_others: usize,
}

impl Default for Mempool {
    fn default() -> Self {
        let pool = mempool::Config::default();
        Self {
            recheck: pool.recheck,
            recheck_timeout: pool.recheck_timeout,
            broadcast: pool.broadcast,
            size: pool.size,
            max_txs_bytes: pool.max_txs_bytes,
            cache_size: pool.cache_size,
            keep_invalid_txs_in_cache: pool.keep_invalid_txs_in_cache,
            max_tx_bytes: pool.max_tx_bytes,
            max_gossip_persistent: pool.max_gossip_persistent,
            max_gossip_others: pool.max_gossip_others,
        }
    }
}

impl Mempool {
    pub fn pool(&self) -> mempool::Config {
        mempool::Config {
            recheck: self.recheck,
            recheck_timeout: self.recheck_timeout,
            broadcast: self.broadcast,
            size: self.size,
            max_txs_bytes: self.max_txs_bytes,
            cache_size: self.cache_size,
            keep_invalid_txs_in_cache: self.keep_invalid_txs_in_cache,
            max_tx_bytes: self.max_tx_bytes,
            max_gossip_persistent: self.max_gossip_persistent,
            max_gossip_others: self.max_gossip_others,
        }
    }
}

/// Call it with every chain ID that a validator finds, before it reads a key or
/// opens its log.
pub(crate) fn refuse_mainnet(chain_id: &str) -> Result<()> {
    if chain_id == MAINNET {
        return Err("the Rust validator is not enabled on mainnet yet".into());
    }
    Ok(())
}

/// The same for the chain that the application names. Most applications do not
/// name one.
pub(crate) async fn refuse_mainnet_application(
    app: &Arc<dyn Application>,
) -> Result<()> {
    let answer = ask_chain(app).await?;
    refuse_mainnet(&String::from_utf8_lossy(&answer.value))
}

/// On mainnet, only a supported platform may sign, and only for an application
/// that names the same chain. Call it before anything else uses `app`.
pub(crate) async fn check_mainnet(
    chain_id: &str,
    app: &Arc<dyn Application>,
) -> Result<()> {
    if chain_id != MAINNET {
        return Ok(());
    }
    check_platform(OS, ARCH)?;
    check_chain(&ask_chain(app).await?, chain_id)
}

async fn ask_chain(app: &Arc<dyn Application>) -> Result<ResponseQuery> {
    let (send, answer) = oneshot::channel();
    let app = app.clone();
    // A blocking task would keep the process alive if the application hangs.
    std::thread::spawn(move || {
        let path = CHAIN_ID_PATH.into();
        let request = RequestQuery {
            path,
            ..Default::default()
        };
        let _ = send.send(app.query(request));
    });
    let answer = timeout(CHAIN_ID_WAIT, answer)
        .await
        .map_err(|_| "the application did not name its chain in time")???;
    Ok(answer)
}

fn check_platform(os: &str, arch: &str) -> Result<()> {
    if os == "linux" && matches!(arch, "x86_64" | "aarch64") {
        return Ok(());
    }
    Err(
        format!("{os} on {arch} cannot run a mainnet validator, use Linux")
            .into(),
    )
}

fn check_chain(answer: &ResponseQuery, chain_id: &str) -> Result<()> {
    if answer.code != 0 || answer.value.is_empty() {
        return Err("the application does not name its chain, upgrade it".into());
    }
    if answer.value != chain_id.as_bytes() {
        let theirs = String::from_utf8_lossy(&answer.value);
        return Err(format!(
            "the application is of chain {theirs:?}, this node of {chain_id:?}"
        )
        .into());
    }
    Ok(())
}

/// Takes the lock of a Go node in `dir`, so that only one of the two nodes can
/// run there. They use the same key and the same record of what it signed, and
/// each reads that record only when it starts.
fn lock_out_go(dir: &Path, backend: &str) -> Result<File> {
    if !KNOWN_BACKENDS.contains(&backend) {
        return Err(format!(
            "a validator cannot start with db_backend = {backend:?}, because \
             it cannot tell whether a Go node with that runs in this home"
        )
        .into());
    }
    let path = dir.join(GO_LOCK);
    if let Some(database) = path.parent() {
        std::fs::create_dir_all(database)?;
    }
    // Nothing else in this process may open the file: closing it anywhere
    // would release the second lock.
    let file = File::options()
        .write(true)
        .create(true)
        .truncate(false)
        .open(&path)?;
    let in_use = || {
        format!(
            "a Go node is running in this home, it holds {}. Stop it first",
            path.display()
        )
    };
    let failed = |e| format!("cannot lock {}: {e}", path.display());
    // GoLevelDB takes this lock, and Pebble the other. Neither sees the other's.
    match file.try_lock() {
        Ok(()) => {}
        Err(TryLockError::WouldBlock) => return Err(in_use().into()),
        Err(TryLockError::Error(e)) => return Err(failed(e).into()),
    }
    match fcntl_lock(&file, FlockOperation::NonBlockingLockExclusive) {
        Ok(()) => Ok(file),
        Err(Errno::AGAIN | Errno::ACCESS) => Err(in_use().into()),
        Err(e) => Err(failed(e.into()).into()),
    }
}

/// Fails if `me` signed one of the `depth` blocks up to `last`. Then the key
/// may still be in use somewhere else.
fn check_recent_commits(
    store: &Store,
    last: i64,
    depth: i64,
    me: &[u8],
) -> Result<()> {
    if depth < 0 {
        return Err("double_sign_check_height cannot be negative".into());
    }
    for height in (last.saturating_sub(depth).max(0) + 1..=last).rev() {
        let Some(commit) = store.seen_commit(height)? else {
            continue;
        };
        if commit.signatures.iter().any(|sig| {
            sig.flag == BlockIdFlag::Commit && sig.validator_address[..] == *me
        }) {
            return Err(format!(
                "this key signed block {height}, one of the last {depth}: see \
                 double_sign_check_height"
            )
            .into());
        }
    }
    Ok(())
}

struct Queues {
    consensus: mpsc::Receiver<PeerEvent>,
    evidence: mpsc::Receiver<PeerEvent>,
}

/// What a node has beyond a follower: evidence, the signer, and consensus.
/// The methods are called once each, in this order.
pub(crate) struct Validator {
    config: Config,
    address: Option<Address>,
    /// Holds the lock of the key from the start on, so that no other process can
    /// take it while this node syncs. `None` if another process has the key.
    signer: Option<FileSigner>,
    txs: Arc<mempool::Pool>,
    evidence: Arc<nibiru_bft_evidence::Pool>,
    queues: Option<Queues>,
    /// Held until consensus has ended.
    go_lock: Arc<File>,
}

impl Validator {
    /// Opens the files. `store` must hold a state. May block.
    pub fn open(
        config: &Config,
        store: &Arc<Store>,
        txs: Arc<mempool::Pool>,
    ) -> Result<Self> {
        let database = config.database();
        let dir = database.parent().unwrap_or(&config.home);
        let go_lock = lock_out_go(dir, &config.base.db_backend)?;
        // Fails now and not after hours of block sync if a file is missing. The
        // key in another process is not known yet.
        let (address, signer) = if config.base.priv_validator_laddr.is_empty() {
            let mut signer = file_signer(config)?;
            let address = signer.public_key()?.address();
            (Some(Address::copy_from_slice(&address)), Some(signer))
        } else {
            (None, None)
        };
        let evidence = nibiru_bft_evidence::Pool::open(
            &database.with_file_name("evidence.redb"),
            store.clone(),
        )?;
        Ok(Self {
            config: config.clone(),
            txs,
            evidence: Arc::new(evidence),
            address,
            signer,
            queues: None,
            go_lock: Arc::new(go_lock),
        })
    }

    /// For the block executor.
    pub fn evidence(&self) -> Arc<nibiru_bft_evidence::Pool> {
        self.evidence.clone()
    }

    /// Who this validator is, if its key is in a file.
    pub fn address(&self) -> Option<Address> {
        self.address.clone()
    }

    /// Registers the channels of consensus and evidence. The switch starts right
    /// after this.
    pub fn register(&mut self, builder: &mut SwitchBuilder) -> Result<()> {
        self.queues = Some(Queues {
            consensus: builder.register(&CHANNELS, EVENT_QUEUE)?,
            evidence: builder
                .register(&[nibiru_bft_evidence::CHANNEL], QUEUE)?,
        });
        Ok(())
    }

    /// Runs the reactors at once, and consensus from the state in `synced`,
    /// which block sync sends when it stops applying blocks. If that closes
    /// instead, the node is stopping. Returns `Ok` when the switch has closed
    /// the queues and the consensus thread has ended.
    pub async fn run(
        mut self,
        switch: Switch,
        store: Arc<Store>,
        executor: Arc<Executor>,
        synced: oneshot::Receiver<Synced>,
        metrics: Arc<Metrics>,
    ) -> Result<()> {
        let queues = self.queues.take().ok_or("no channels registered")?;
        let settings = &self.config.consensus;
        let gossip = GossipConfig {
            gossip_sleep: settings.peer_gossip_sleep_duration,
            maj23_sleep: settings.peer_query_maj23_sleep_duration,
        };
        let initial_height = store
            .state()?
            .ok_or("the store has no state")?
            .initial_height;
        let reactor =
            Reactor::new(gossip, initial_height, switch.clone(), store.clone());
        let (begin, start) = oneshot::channel();
        let peers = tokio::spawn(reactor.clone().run(queues.consensus, start));
        let evidence = tokio::spawn(nibiru_bft_evidence::gossip(
            queues.evidence,
            self.evidence.clone(),
        ));
        let consensus = async {
            let Ok(Synced { state, .. }) = synced.await else {
                return Ok(());
            };
            metrics.block_syncing().store(false, Ordering::Relaxed);
            self.decide(state, store, executor, &reactor, begin, metrics)
                .await
        };
        // Waits for all of them even if one fails, so that nothing signs any
        // more once this returns. The others end when their queues close.
        let ended = tokio::join!(
            or_stop(&switch, consensus),
            or_stop(&switch, async { Ok(peers.await?) }),
            or_stop(&switch, async { Ok(evidence.await?) }),
        );
        ended.0.and(ended.1).and(ended.2)
    }

    /// Runs consensus after the last block of `state`. Nothing else uses the
    /// signer, so nothing can sign while the node still syncs.
    async fn decide(
        &mut self,
        state: State,
        store: Arc<Store>,
        executor: Arc<Executor>,
        reactor: &Reactor,
        begin: oneshot::Sender<Inbox>,
        metrics: Arc<Metrics>,
    ) -> Result<()> {
        let height = state.last_block_height;
        tracing::info!(height, "block sync is done, consensus starts");
        let config = self.config.clone();
        let evidence = self.evidence.clone();
        let mut tell_peers = reactor.listener();
        let mut rounds = Rounds::new(metrics.clone());
        let listener = Box::new(move |state: &RoundState, event: &Event| {
            tell_peers(state, event);
            rounds.hear(state, event);
        });
        // Replaying the log blocks.
        let go_lock = self.go_lock.clone();
        let known = metrics.clone();
        let signer = self.signer.take();
        let opened = spawn_blocking(move || -> Result<_> {
            let _go_lock = go_lock;
            let signer: Box<dyn Signer> = match signer {
                Some(signer) => Box::new(signer),
                None => {
                    let addr = &config.base.priv_validator_laddr;
                    Box::new(RemoteSigner::listen(addr, &state.chain_id)?)
                }
            };
            let mut signer = Box::new(KnownSigner {
                signer,
                metrics: known,
            });
            let depth = config.consensus.double_sign_check_height;
            if depth != 0 {
                let me = signer.public_key()?.address();
                check_recent_commits(&store, height, depth, &me)?;
            }
            let parts = Parts {
                log: config.home.join(&config.consensus.wal_file),
                store,
                executor,
                signer: Some(signer),
                evidence,
                listener,
            };
            Ok(Driver::new(config.consensus.machine(), state, parts)?)
        });
        let (driver, inbox) = opened.await??;
        let (control, round_state) =
            (inbox.control.clone(), inbox.state.clone());
        // Fails only if the reactor has ended, and then the driver ends too.
        let _ = begin.send(inbox);
        let runtime = Handle::current();
        let go_lock = self.go_lock.clone();
        let mut thread: JoinHandle<_> = spawn_blocking(move || {
            let _go_lock = go_lock;
            driver.run(&runtime)
        });
        let announcing = async {
            if self.config.consensus.waits_for_txs() {
                announce_txs(&self.txs, control, round_state).await;
            }
            pending::<()>().await
        };
        tokio::select! {
            ended = &mut thread => Ok(ended??),
            () = announcing => unreachable!("it never ends"),
        }
    }
}

pub(crate) fn file_signer(config: &Config) -> Result<FileSigner> {
    let base = &config.base;
    let state = config.home.join(&base.priv_validator_state_file);
    if !state.try_exists()? {
        return Err(format!(
            "{} is missing. Only the file from this validator's last run will \
             do: an older copy could make it sign twice. Without that file, do \
             not use the key again until its owner is sure at which height it \
             last signed",
            state.display()
        )
        .into());
    }
    // Never makes a new key.
    let key = config.home.join(&base.priv_validator_key_file);
    Ok(FileSigner::load(&key, &state)?)
}

/// Tells the metrics whose key it is, each time the driver asks: at the start
/// and after each block. A remote signer can come later than that, or come back
/// with another key.
struct KnownSigner {
    signer: Box<dyn Signer>,
    metrics: Arc<Metrics>,
}

impl Signer for KnownSigner {
    fn public_key(&mut self) -> nibiru_bft::Result<PublicKey> {
        let key = self.signer.public_key()?;
        self.metrics.set_validator(&key.address());
        Ok(key)
    }

    fn sign_vote(
        &mut self,
        chain_id: &str,
        vote: &mut Vote,
    ) -> nibiru_bft::Result<()> {
        self.signer.sign_vote(chain_id, vote)
    }

    fn sign_proposal(
        &mut self,
        chain_id: &str,
        proposal: &mut Proposal,
    ) -> nibiru_bft::Result<()> {
        self.signer.sign_proposal(chain_id, proposal)
    }
}

/// Tells consensus once per height that there are transactions. Returns when
/// consensus has ended.
async fn announce_txs(
    pool: &mempool::Pool,
    control: mpsc::Sender<Input>,
    mut state: watch::Receiver<Arc<RoundState>>,
) {
    let mut announced = 0;
    loop {
        let height = state.borrow_and_update().height;
        if height > announced {
            pool.not_empty().await;
            if control.send(Input::TxsAvailable).await.is_err() {
                return;
            }
            announced = height;
        }
        if state.changed().await.is_err() {
            return;
        }
    }
}

#[cfg(test)]
mod tests {
    use std::io::{BufRead, BufReader};
    use std::process::{Child, Command, Stdio};

    use nibiru_bft_types::{BlockId, Commit, CommitSig, PartSetHeader, Time};

    use super::*;
    use crate::test_locks::{released, spawn};

    #[test]
    fn reads_the_settings_that_go_writes() {
        let config: Config = toml::from_str(
            r#"
            priv_validator_key_file = "config/key.json"
            [mempool]
            size = 7
            keep-invalid-txs-in-cache = true
            recheck_timeout = "1s"
            experimental_max_gossip_connections_to_persistent_peers = 4
            experimental_max_gossip_connections_to_non_persistent_peers = 5
            [consensus]
            wal_file = "data/other/wal"
            timeout_commit = "1.5s"
            create_empty_blocks_interval = "0s"
            block_time_tolerance = "1m0s"
            double_sign_check_height = 3
            "#,
        )
        .unwrap();
        assert_eq!(
            config.base.priv_validator_key_file,
            PathBuf::from("config/key.json")
        );
        assert!(config.base.priv_validator_laddr.is_empty());
        assert_eq!(config.mempool.size, 7);
        assert!(config.mempool.keep_invalid_txs_in_cache);
        assert_eq!(config.mempool.cache_size, 10_000, "Go's default");
        let pool = config.mempool.pool();
        assert_eq!((pool.max_gossip_persistent, pool.max_gossip_others), (4, 5));
        assert_eq!(config.consensus.timeout_commit, Duration::from_millis(1500));
        assert_eq!(
            config.consensus.block_time_tolerance,
            Duration::from_secs(60)
        );
        assert_eq!(config.consensus.double_sign_check_height, 3);
        assert!(!config.consensus.waits_for_txs());
    }

    #[test]
    fn mainnet_needs_linux_and_an_application_of_the_same_chain() {
        for (os, arch, good) in [
            ("linux", "x86_64", true),
            ("linux", "aarch64", true),
            ("linux", "riscv64", false),
            ("macos", "aarch64", false),
        ] {
            assert_eq!(check_platform(os, arch).is_ok(), good, "{os} {arch}");
        }
        let answer = |code, value: &'static str| ResponseQuery {
            code,
            value: value.as_bytes().into(),
            ..Default::default()
        };
        assert!(check_chain(&answer(0, MAINNET), MAINNET).is_ok());
        assert!(check_chain(&answer(0, "other-1"), MAINNET).is_err());
        assert!(check_chain(&answer(0, ""), MAINNET).is_err());
        assert!(check_chain(&answer(1, MAINNET), MAINNET).is_err());
    }

    #[test]
    fn refuses_a_key_that_signed_a_recent_block() {
        let dir = tempfile::tempdir().unwrap();
        let store = Store::open(&dir.path().join("db")).unwrap();
        let me = [7; 20];
        let block_id = BlockId {
            hash: vec![1; 32].into(),
            parts: PartSetHeader {
                total: 1,
                hash: vec![2; 32].into(),
            },
        };
        for (height, flag, signer) in [
            (4, BlockIdFlag::Commit, me),
            (5, BlockIdFlag::Commit, [8; 20]),
            (6, BlockIdFlag::Nil, me),
        ] {
            let sig = CommitSig {
                flag,
                validator_address: signer.to_vec().into(),
                timestamp: Time::ZERO,
                signature: vec![1; 64].into(),
            };
            let commit = Commit {
                height,
                round: 0,
                block_id: block_id.clone(),
                signatures: vec![sig],
            };
            store.save_seen_commit(&commit).unwrap();
        }
        // The last block is 7, which has no commit here.
        for (depth, good) in
            [(0, true), (3, true), (4, false), (100, false), (-1, false)]
        {
            let checked = check_recent_commits(&store, 7, depth, &me);
            assert_eq!(checked.is_ok(), good, "depth {depth}: {checked:?}");
        }
    }

    #[test]
    fn does_not_sign_without_the_record_of_its_signatures() {
        let home = tempfile::tempdir().unwrap();
        let config = Config {
            home: home.path().into(),
            ..Default::default()
        };
        let reason = file_signer(&config).err().unwrap().to_string();
        assert!(reason.contains("priv_validator_state.json"), "{reason}");
        assert!(
            reason.contains("from this validator's last run"),
            "{reason}"
        );
        assert!(reason.contains("older copy could"), "{reason}");
        assert!(reason.contains("do not use the key again"), "{reason}");
    }

    #[test]
    fn needs_a_backend_whose_lock_it_knows() {
        let backend = |text| toml::from_str::<Config>(text).unwrap().base;
        for (text, good) in [
            ("", true),
            ("db_backend = \"\"", true),
            ("db_backend = \"goleveldb\"", true),
            ("db_backend = \"pebbledb\"", true),
            ("db_backend = \"rocksdb\"", false),
        ] {
            let dir = tempfile::tempdir().unwrap();
            let locked = lock_out_go(dir.path(), &backend(text).db_backend);
            assert_eq!(locked.is_ok(), good, "{text}: {locked:?}");
        }
    }

    /// Runs Go's database on `dir` until the returned process is dropped, and
    /// returns what it says first.
    fn go_opens(dir: &Path, backend: &str) -> (Child, String) {
        let mut command = Command::new("go");
        command
            .args(["run", "-tags", "pebbledb"])
            .args(["./node/crates/bft-node/testdata/golock", backend])
            .arg(dir)
            .current_dir(concat!(env!("CARGO_MANIFEST_DIR"), "/../../.."))
            .stdin(Stdio::piped())
            .stdout(Stdio::piped());
        let mut go = spawn(&mut command).unwrap();
        let mut line = String::new();
        let out = go.stdout.take().unwrap();
        BufReader::new(out).read_line(&mut line).unwrap();
        (go, line.trim().into())
    }

    #[test]
    fn does_not_run_beside_a_go_node() {
        for backend in [GO_BACKEND, "pebbledb"] {
            let dir = tempfile::tempdir().unwrap();
            let lock = || lock_out_go(dir.path(), backend);
            let ours = lock().unwrap();
            let (mut go, said) = go_opens(dir.path(), backend);
            go.wait().unwrap();
            assert!(said.contains("temporarily unavailable"), "{said}");
            drop(ours);
            released();
            drop(lock().expect("we can start again"));
            released();

            let (mut go, said) = go_opens(dir.path(), backend);
            assert_eq!(said, "open", "{backend}");
            let error = lock().unwrap_err().to_string();
            assert!(error.contains("a Go node is running"), "{error}");
            drop(go.stdin.take());
            go.wait().unwrap();
            lock().expect("data of a stopped Go node is fine");
        }
    }
}
