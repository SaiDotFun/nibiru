//! The Rust node in one process: the application, the block store, and the
//! servers for consensus RPC, gRPC, REST and Ethereum RPC.
//!
//! It runs only on a localnet. There it makes the blocks alone, or follows the
//! peers that `config.toml` names.

mod config;
mod follower;
mod index;
mod solo;

use std::future::Future;
use std::net::SocketAddr;
use std::path::Path;
use std::sync::atomic::AtomicBool;
use std::sync::{mpsc as blocking, Arc};
use std::time::Duration;

use nibiru_bft::TxLimits;
use nibiru_bft_crypto::{NodeKey, PrivateKey};
use nibiru_bft_mempool::{Config as PoolConfig, Pool};
use nibiru_bft_p2p::Switch;
use nibiru_bft_state::{handshake, CommittedBlock, Executor, Genesis, Store};
use nibiru_bft_types::proto::p2p::{DefaultNodeInfo, DefaultNodeInfoOther};
use nibiru_bft_types::{max_data_bytes, Bytes, MAX_BLOCK_SIZE};
use nibiru_node::NodeApp;
use nibiru_node_eth_rpc::{serve as serve_ethereum, EthApi};
use nibiru_node_grpc::{serve_grpc, serve_rest, Service, VersionInfo};
use nibiru_node_rpc::{NativeNode, Parts, Server};
use tokio::net::TcpListener;
use tokio::sync::{broadcast, mpsc, oneshot, watch};
use tokio::task::{spawn_blocking, JoinHandle, JoinSet};

pub use config::Config;
use follower::Follower;
use index::Index;
use solo::{NoEvidence, Solo};

pub type Error = Box<dyn std::error::Error + Send + Sync>;
pub type Result<T> = std::result::Result<T, Error>;

/// This program's data, in the home directory.
const DATA: &str = "rust-data";

/// Requests of gRPC and REST that run at a time, and gRPC connections.
const QUERIES: usize = 64;
const GRPC_CONNECTIONS: usize = 900;
const QUERY_TIME: Duration = Duration::from_secs(10);

/// A node that has blocks and answers requests.
pub struct Node {
    /// The last block when the servers started.
    pub height: i64,
    pub addresses: Addresses,
    store: Arc<Store>,
    servers: JoinSet<&'static str>,
    stop_servers: watch::Sender<bool>,
    blocks: JoinHandle<Result<()>>,
    /// Dropping it ends `blocks` after the block in progress.
    stop_blocks: Box<dyn Send + Sync>,
    /// Gets an error of the application that nothing else reports.
    failed: mpsc::Receiver<String>,
}

/// Where the servers listen.
#[derive(Clone, Debug)]
pub struct Addresses {
    pub rpc: SocketAddr,
    pub grpc: SocketAddr,
    pub rest: SocketAddr,
    /// None unless `json-rpc.enable` is set, as in Go.
    pub ethereum: Vec<SocketAddr>,
}

/// What gives the node its blocks.
enum Blocks {
    Solo(Solo),
    Follower(Follower),
}

struct Opened {
    blocks: Blocks,
    index: Arc<Index>,
    /// The blocks since before the index was opened.
    committed: broadcast::Receiver<Arc<CommittedBlock>>,
    node: Arc<NativeNode>,
    store: Arc<Store>,
    height: i64,
    failed: mpsc::Receiver<String>,
}

/// What this node serves, whatever makes its blocks.
struct Source {
    blocks: Blocks,
    store: Arc<Store>,
    executor: Arc<Executor>,
    pool: Option<Arc<Pool>>,
    pool_config: PoolConfig,
    node_info: DefaultNodeInfo,
    peer_listeners: Vec<String>,
    switch: Option<Switch>,
    catching_up: Arc<AtomicBool>,
}

fn node_info(
    home: &Path,
    config: &Config,
    listen: &str,
) -> Result<DefaultNodeInfo> {
    let key = NodeKey::load_or_generate(&home.join("config/node_key.json"))?.0;
    Ok(DefaultNodeInfo {
        default_node_id: hex::encode(key.public().address()),
        listen_addr: listen.into(),
        // The channels of a Go node. CosmJS does not connect without any.
        channels: Bytes::from_static(
            b"\x40\x20\x21\x22\x23\x30\x38\x60\x61\x00",
        ),
        moniker: config.bft.moniker.clone(),
        ..Default::default()
    })
}

/// Opens the stores of a node that makes its blocks alone, and brings them to
/// the same height. It blocks.
fn open_solo(
    home: &Path,
    config: &Config,
    genesis: Genesis,
    key: PrivateKey,
    app: Arc<NodeApp>,
) -> Result<Source> {
    let chain_id = &genesis.state.chain_id;
    let store = Arc::new(Store::open(&home.join(DATA).join("bft.redb"))?);
    if let Some(ours) = store.state()?.map(|state| state.chain_id) {
        if ours != *chain_id {
            return Err(format!(
                "the data is of chain {ours:?}, the genesis of {chain_id:?}"
            )
            .into());
        }
    }
    let state = handshake(&*app, &store, &genesis)?;

    // The same limits as the executor sets after each block.
    let block = &state.consensus_params.block;
    let max_bytes = match block.max_bytes {
        -1 => MAX_BLOCK_SIZE,
        max => max,
    };
    let limits = TxLimits {
        max_bytes: max_data_bytes(max_bytes, 0, state.validators.len())?,
        max_gas: block.max_gas,
    };
    let pool_config = PoolConfig::default();
    let pool = Arc::new(Pool::new(
        app.clone(),
        pool_config.clone(),
        state.last_block_height,
        limits,
    ));
    let executor = Arc::new(Executor::new(
        app,
        store.clone(),
        pool.clone(),
        Arc::new(NoEvidence),
        None,
    ));
    Ok(Source {
        blocks: Blocks::Solo(Solo::new(
            executor.clone(),
            store.clone(),
            state,
            key,
        )?),
        store,
        executor,
        pool: Some(pool),
        pool_config,
        // Port 0, because this node accepts no peers.
        node_info: node_info(home, config, "tcp://127.0.0.1:0")?,
        peer_listeners: Vec::new(),
        switch: None,
        catching_up: Arc::default(),
    })
}

/// Starts following. Blocks can arrive at once.
async fn follow(
    home: &Path,
    config: &Config,
    laddr: &str,
    app: Arc<NodeApp>,
) -> Result<Source> {
    let follower = Follower::start(home, &config.bft, app).await?;
    let node = &follower.node;
    Ok(Source {
        store: node.store.clone(),
        executor: node.executor.clone(),
        pool: None,
        pool_config: PoolConfig::default(),
        node_info: node_info(home, config, &format!("tcp://{laddr}"))?,
        // What Go says without an external address.
        peer_listeners: vec!["Listener(@)".into()],
        switch: Some(node.switch.clone()),
        catching_up: follower.catching_up.clone(),
        blocks: Blocks::Follower(follower),
    })
}

async fn open(home: &Path, config: Config, rpc: SocketAddr) -> Result<Opened> {
    let path = home.join("config/genesis.json");
    let file =
        std::fs::read(&path).map_err(|e| format!("{}: {e}", path.display()))?;
    let genesis = Genesis::from_json(&file)?;
    // Before anything is created for a chain that this program must not touch.
    solo::check_localnet(&genesis.state.chain_id)?;
    // It has the format of a node key, with two more fields.
    let path = home.join("config/priv_validator_key.json");
    let key = NodeKey::load(&path)
        .map_err(|e| format!("{}: {e}", path.display()))?
        .0;
    let public_key = key.public();

    // Not `data`, where a Go node keeps its own.
    let data = home.join(DATA);
    std::fs::create_dir_all(&data)?;
    let prices = config.app.minimum_gas_prices.clone();
    let dir = data.join("app");
    let app = spawn_blocking(move || NodeApp::open(&dir, prices)).await??;
    let app = Arc::new(app);
    let mut source = match &config.bft.p2p {
        Some(p2p) => follow(home, &config, &p2p.laddr, app.clone()).await?,
        None => {
            let (home, app) = (home.to_path_buf(), app.clone());
            spawn_blocking(move || open_solo(&home, &config, genesis, key, app))
                .await??
        }
    };
    source.node_info.other = Some(DefaultNodeInfoOther {
        rpc_address: format!("tcp://{rpc}"),
        ..Default::default()
    });

    let (report, failed) = mpsc::channel(1);
    let committed = source.executor.subscribe();
    let blocks = source.blocks;
    let served = spawn_blocking(move || -> Result<_> {
        let store = source.store;
        let height = store.height()?;
        let dir = data.join("index");
        let index = Arc::new(Index::open(&dir, store.clone(), rpc)?);
        let parts = Parts {
            store: store.clone(),
            executor: source.executor,
            app,
            pool: source.pool,
            pool_config: source.pool_config,
            // A full channel already stops the node.
            app_failed: Box::new(move |e| {
                let _ = report.try_send(format!("the application failed: {e}"));
            }),
            catching_up: source.catching_up,
            index: Some(index.clone()),
            node_info: source.node_info,
            peer_listeners: source.peer_listeners,
            switch: source.switch,
            public_key,
        };
        let node = Arc::new(NativeNode::new(parts, &file)?);
        Ok((index, node, store, height))
    });
    let (index, node, store, height) = match served.await? {
        Ok(served) => served,
        Err(e) => {
            // It is running already, unlike the other kind.
            if let Blocks::Follower(follower) = blocks {
                if let Err(e) = follower.node.stop().await {
                    eprintln!("block sync: {e}");
                }
            }
            return Err(e);
        }
    };
    Ok(Opened {
        blocks,
        index,
        committed,
        node,
        store,
        height,
        failed,
    })
}

async fn listen(
    setting: &str,
    address: &str,
) -> Result<(TcpListener, SocketAddr)> {
    let listener = TcpListener::bind(address)
        .await
        .map_err(|e| format!("{setting} {address}: {e}"))?;
    let address = listener.local_addr()?;
    Ok((listener, address))
}

impl Node {
    /// Starts the node of a home directory.
    pub async fn start(home: &Path) -> Result<Self> {
        let config = Config::load(home)?;
        let app = &config.app;
        // Before the stores, so that a port in use changes nothing.
        let (rpc, rpc_address) =
            listen("rpc.laddr", &config.bft.rpc.laddr).await?;
        let (grpc, grpc_address) =
            listen("grpc.address", &app.grpc.address).await?;
        let (rest, rest_address) =
            listen("api.address", &app.api.address).await?;
        let ethereum_settings = app.json_rpc.clone();
        let (mut ethereum, mut ethereum_addresses) = (vec![], vec![]);
        for address in &ethereum_settings.addresses {
            let (listener, address) = listen("json-rpc", address).await?;
            ethereum.push(listener);
            ethereum_addresses.push(address);
        }
        let addresses = Addresses {
            rpc: rpc_address,
            grpc: grpc_address,
            rest: rest_address,
            ethereum: ethereum_addresses,
        };

        let wait = config.bft.consensus.timeout_commit;
        let opened = open(home, config, rpc_address).await?;
        let node = opened.node;

        let version = VersionInfo {
            name: "nibiru".into(),
            app_name: "nibirud".into(),
            version: env!("CARGO_PKG_VERSION").into(),
            ..Default::default()
        };
        let queries = Service::new(node.clone(), version, QUERIES, QUERY_TIME);
        let api = EthApi::new(node.clone(), ethereum_settings.limits)
            .await
            .map_err(|e| e.message)?;
        let index = opened.index;
        let consensus =
            Server::new(node, Some(index.clone()), Default::default());

        let stop_servers = watch::Sender::new(false);
        let stopped = || {
            let mut stop = stop_servers.subscribe();
            async move {
                // An error means that the node is gone, which is a stop too.
                let _ = stop.wait_for(|stop| *stop).await;
            }
        };
        let mut servers = JoinSet::new();
        let stop = stopped();
        servers.spawn(async {
            consensus.serve_until(rpc, stop).await;
            "consensus RPC"
        });
        let (service, stop) = (queries.clone(), stopped());
        servers.spawn(async {
            let ended = serve_grpc(service, grpc, GRPC_CONNECTIONS, stop);
            if let Err(e) = ended.await {
                eprintln!("gRPC: {e}");
            }
            "gRPC"
        });
        let stop = stopped();
        servers.spawn(async {
            serve_rest(queries, rest, Default::default(), false, stop).await;
            "REST"
        });
        let stop = stopped();
        servers.spawn(async {
            let api = Arc::new(api);
            let limits = ethereum_settings.server;
            serve_ethereum(ethereum, api, limits, stop).await;
            "Ethereum RPC"
        });

        // It ends once the executor is gone. Nobody waits for it: what it did
        // not write by then, the next start catches up.
        let committed = opened.committed;
        spawn_blocking(move || index.follow(committed));
        let (blocks, stop_blocks): (_, Box<dyn Send + Sync>) =
            match opened.blocks {
                Blocks::Solo(solo) => {
                    let (stop_blocks, stop) = blocking::channel::<()>();
                    let blocks = spawn_blocking(move || solo.run(stop, wait));
                    (blocks, Box::new(stop_blocks))
                }
                Blocks::Follower(follower) => {
                    let (stop_blocks, stop) = oneshot::channel::<()>();
                    (tokio::spawn(follower.run(stop)), Box::new(stop_blocks))
                }
            };
        Ok(Self {
            height: opened.height,
            addresses,
            store: opened.store,
            servers,
            stop_servers,
            blocks,
            stop_blocks,
            failed: opened.failed,
        })
    }

    /// Runs until `stop` resolves or a part fails, and returns the last block's
    /// height or what failed. By then the servers have closed their
    /// connections, the last block is complete, and the stores are closed once
    /// the runtime has ended its blocking work.
    pub async fn run(mut self, stop: impl Future<Output = ()>) -> Result<i64> {
        let mut blocks = None;
        let mut failure: Option<Error> = tokio::select! {
            () = stop => None,
            Some(why) = self.failed.recv() => Some(why.into()),
            Some(server) = self.servers.join_next() => {
                Some(format!("a server ended: {server:?}").into())
            }
            ended = &mut self.blocks => {
                blocks = Some(ended);
                None
            }
        };
        // Blocks go on, for the requests that wait for one.
        self.stop_servers.send_replace(true);
        while self.servers.join_next().await.is_some() {}
        drop(self.stop_blocks);
        let blocks = match blocks {
            Some(ended) => ended,
            None => self.blocks.await,
        };
        if let Err(e) = blocks.map_err(Error::from).and_then(|ended| ended) {
            failure.get_or_insert(e);
        }
        match failure {
            Some(e) => Err(e),
            None => Ok(self.store.height()?),
        }
    }
}
