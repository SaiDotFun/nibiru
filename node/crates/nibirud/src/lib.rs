//! The Rust node in one process: the application, the block store, and the
//! servers for consensus RPC, gRPC, REST and Ethereum RPC.
//!
//! It makes blocks alone, so it runs only on a localnet.

mod config;
mod index;
mod solo;

use std::future::Future;
use std::net::SocketAddr;
use std::path::Path;
use std::sync::{mpsc as blocking, Arc};
use std::time::Duration;

use nibiru_bft::TxLimits;
use nibiru_bft_crypto::NodeKey;
use nibiru_bft_mempool::{Config as PoolConfig, Pool};
use nibiru_bft_state::{handshake, Executor, Genesis, Store};
use nibiru_bft_types::proto::p2p::{DefaultNodeInfo, DefaultNodeInfoOther};
use nibiru_bft_types::{max_data_bytes, Bytes, MAX_BLOCK_SIZE};
use nibiru_node::NodeApp;
use nibiru_node_eth_rpc::EthApi;
use nibiru_node_grpc::{serve_grpc, serve_rest, Service, VersionInfo};
use nibiru_node_rpc::{ChainBackend, NativeNode, Parts, Server};
use tokio::net::TcpListener;
use tokio::sync::{mpsc, watch};
use tokio::task::{spawn_blocking, JoinHandle, JoinSet};

pub use config::Config;
use index::Index;
use solo::{NoEvidence, Solo};

pub type Error = Box<dyn std::error::Error + Send + Sync>;
pub type Result<T> = std::result::Result<T, Error>;

/// Requests of gRPC and REST that run at a time, and gRPC connections.
const QUERIES: usize = 64;
const GRPC_CONNECTIONS: usize = 900;
const QUERY_TIME: Duration = Duration::from_secs(10);

/// A node that makes blocks and answers requests.
pub struct Node {
    /// The last block before the start.
    pub height: i64,
    pub addresses: Addresses,
    store: Arc<Store>,
    servers: JoinSet<&'static str>,
    stop_servers: watch::Sender<bool>,
    blocks: JoinHandle<Result<()>>,
    /// Dropping it ends `blocks` after the block in progress.
    stop_blocks: blocking::Sender<()>,
    /// Follows the blocks until the executor is gone.
    index: JoinHandle<Result<()>>,
    /// Gets an error of the application that nothing else reports.
    failed: mpsc::Receiver<String>,
}

/// Where the servers listen.
#[derive(Clone, Copy, Debug)]
pub struct Addresses {
    pub rpc: SocketAddr,
    pub grpc: SocketAddr,
    pub rest: SocketAddr,
    pub ethereum: SocketAddr,
}

struct Opened {
    solo: Solo,
    index: Arc<Index>,
    node: Arc<NativeNode>,
    store: Arc<Store>,
    height: i64,
    failed: mpsc::Receiver<String>,
}

/// Opens the stores and brings them to the same height. It blocks.
fn open(home: &Path, config: &Config, rpc: SocketAddr) -> Result<Opened> {
    let path = home.join("config/genesis.json");
    let file =
        std::fs::read(&path).map_err(|e| format!("{}: {e}", path.display()))?;
    let genesis = Genesis::from_json(&file)?;
    let chain_id = &genesis.state.chain_id;
    // Before anything is created for a chain that this program must not sign.
    solo::check_localnet(chain_id)?;
    // It has the format of a node key, with two more fields.
    let path = home.join("config/priv_validator_key.json");
    let key = NodeKey::load(&path)
        .map_err(|e| format!("{}: {e}", path.display()))?
        .0;

    let node_key =
        NodeKey::load_or_generate(&home.join("config/node_key.json"))?.0;
    let node_info = DefaultNodeInfo {
        default_node_id: hex::encode(node_key.public().address()),
        // Port 0, because this node accepts no peers.
        listen_addr: "tcp://127.0.0.1:0".into(),
        // The channels of a Go node. CosmJS does not connect without any.
        channels: Bytes::from_static(
            b"\x40\x20\x21\x22\x23\x30\x38\x60\x61\x00",
        ),
        moniker: config.bft.moniker.clone(),
        other: Some(DefaultNodeInfoOther {
            rpc_address: format!("tcp://{rpc}"),
            ..Default::default()
        }),
        ..Default::default()
    };

    // Not `data`, where a Go node keeps its own.
    let data = home.join("rust-data");
    std::fs::create_dir_all(&data)?;
    let store = Arc::new(Store::open(&data.join("bft.redb"))?);
    if let Some(ours) = store.state()?.map(|state| state.chain_id) {
        if ours != *chain_id {
            return Err(format!(
                "the data is of chain {ours:?}, the genesis of {chain_id:?}"
            )
            .into());
        }
    }
    let prices = config.app.minimum_gas_prices.clone();
    let app = Arc::new(NodeApp::open(&data.join("app"), prices)?);
    let state = handshake(&*app, &store, &genesis)?;
    let height = state.last_block_height;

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
    let pool =
        Arc::new(Pool::new(app.clone(), pool_config.clone(), height, limits));
    let executor = Arc::new(Executor::new(
        app.clone(),
        store.clone(),
        pool.clone(),
        Arc::new(NoEvidence),
        None,
    ));
    let index = Arc::new(Index::open(&data.join("index"), store.clone(), rpc)?);
    let (report, failed) = mpsc::channel(1);
    let parts = Parts {
        store: store.clone(),
        executor: executor.clone(),
        app,
        pool,
        pool_config,
        // A full channel already stops the node.
        app_failed: Box::new(move |e| {
            let _ = report.try_send(format!("the application failed: {e}"));
        }),
        catching_up: Arc::default(),
        index: Some(index.clone()),
        node_info,
        public_key: key.public(),
    };
    Ok(Opened {
        solo: Solo::new(executor, store.clone(), state, key)?,
        index,
        node: Arc::new(NativeNode::new(parts, &file)?),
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
        let (ethereum, ethereum_address) =
            listen("json-rpc.address", &app.json_rpc.address).await?;
        let addresses = Addresses {
            rpc: rpc_address,
            grpc: grpc_address,
            rest: rest_address,
            ethereum: ethereum_address,
        };

        let wait = config.bft.consensus.timeout_commit;
        let home = home.to_path_buf();
        let opened =
            spawn_blocking(move || open(&home, &config, rpc_address)).await??;
        let node = opened.node;

        let version = VersionInfo {
            name: "nibiru".into(),
            app_name: "nibirud".into(),
            version: env!("CARGO_PKG_VERSION").into(),
            ..Default::default()
        };
        let queries = Service::new(node.clone(), version, QUERIES, QUERY_TIME);
        let api = EthApi::new(node.clone(), Default::default())
            .await
            .map_err(|e| e.message)?;
        let index = opened.index;
        // Before the first new block.
        let committed = node.subscribe();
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
            // shortcut: a stop cuts running requests off here, until a4's
            // `serve` takes a future to stop it like the others.
            tokio::select! {
                () = nibiru_node_eth_rpc::serve(
                    ethereum,
                    Arc::new(api),
                    Default::default(),
                ) => {}
                () = stop => {}
            }
            "Ethereum RPC"
        });

        let (stop_blocks, stop) = blocking::channel();
        let solo = opened.solo;
        Ok(Self {
            height: opened.height,
            addresses,
            store: opened.store,
            servers,
            stop_servers,
            blocks: spawn_blocking(move || solo.run(stop, wait)),
            stop_blocks,
            index: spawn_blocking(move || index.follow(committed)),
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
            // It ends by itself only with an error. After a stop nobody waits
            // for it: what it did not write, the next start catches up.
            ended = &mut self.index => {
                Some(format!("the transaction index ended: {ended:?}").into())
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
