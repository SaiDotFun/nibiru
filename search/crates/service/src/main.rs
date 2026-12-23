//! Indexes blocks from a node and serves the node's search methods.

mod counted;
mod evm;
mod live;

use std::error::Error;
use std::net::SocketAddr;
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::Duration;

use clap::Parser;
use nibiru_search_api::{Api, Limits, Node, Progress, Server};
use nibiru_search_backfill::Config;
use nibiru_search_feed::{Options, RpcSource};
use nibiru_search_store::{Engine, Fjall, Store};
use nibiru_search_types::{BlockSource, SearchStore};
use tokio::signal::unix::{signal, SignalKind};

use counted::Counted;
use live::{Confirm, LiveSource, Patience, MAX_UNCONFIRMED};

#[derive(Parser)]
#[command(name = "nibiru-search", about, version)]
struct Args {
    /// Index directory, created if it does not exist.
    #[arg(long)]
    db: PathBuf,
    /// Index directory for Ethereum logs and receipts. The default is --db with
    /// `.evm` added. It is filled from --db, so it can be deleted.
    #[arg(long)]
    evm_db: Option<PathBuf>,
    /// RPC of the node to follow, such as http://127.0.0.1:26657.
    #[arg(long)]
    node: String,
    /// RPC of a node with full history. The default is --node.
    #[arg(long)]
    archive: Option<String>,
    /// Unix socket on which the node sends new blocks. They arrive one block
    /// earlier than over --node, which remains in use to confirm them and
    /// whenever the socket fails.
    #[arg(long)]
    stream: Option<PathBuf>,
    /// Blocks of any other chain are refused.
    #[arg(long)]
    chain_id: String,
    /// Lowest height to index.
    #[arg(long, default_value_t = 1, value_parser = clap::value_parser!(u64).range(1..))]
    first_height: u64,
    /// Average limit for reading history.
    #[arg(long, default_value_t = 50, value_parser = clap::value_parser!(u32).range(1..))]
    blocks_per_second: u32,
    #[arg(long, default_value = "127.0.0.1:26659")]
    listen: SocketAddr,
    /// Memory for the index cache, in MiB.
    #[arg(long, default_value_t = 256)]
    cache_mib: u64,
    #[arg(long, default_value_t = 1000, value_parser = at_least_one)]
    max_connections: usize,
    /// Searches that run at the same time.
    #[arg(long, default_value_t = 8, value_parser = at_least_one)]
    max_searches: usize,
    /// Seconds before a search is stopped.
    #[arg(long, default_value_t = 5, value_parser = clap::value_parser!(u64).range(1..))]
    search_seconds: u64,
    /// Blocks the index may be behind before /health fails.
    #[arg(long, default_value_t = 30)]
    max_lag: u64,
    /// Address for Prometheus to read /metrics. Off by default.
    #[arg(long)]
    metrics: Option<SocketAddr>,
}

/// How long a stop waits for the batch that is being written.
const STOP_TIME: Duration = Duration::from_secs(10);

fn at_least_one(text: &str) -> Result<usize, String> {
    match text.parse() {
        Ok(0) => Err("must be at least 1".into()),
        Ok(n) => Ok(n),
        Err(e) => Err(format!("{e}")),
    }
}

#[tokio::main]
async fn main() -> Result<(), Box<dyn Error>> {
    let args = Args::parse();
    let archive_url = args.archive.clone().unwrap_or_else(|| args.node.clone());
    let progress = Arc::new(Progress::default());
    let engine = Counted {
        engine: Fjall::open(&args.db, args.cache_mib << 20)?,
        reads: progress.keys_read.clone(),
    };
    let store = Arc::new(Store::new(engine)?);

    let evm_db: PathBuf = args.evm_db.clone().unwrap_or_else(|| {
        let mut path = args.db.clone().into_os_string();
        path.push(".evm");
        path.into()
    });
    let evm = Arc::new(evm::open(
        &evm_db,
        &store,
        &args.chain_id,
        args.first_height,
    )?);

    let search_time = Duration::from_secs(args.search_seconds);
    let mut urls = vec![args.node.clone(), archive_url.clone()];
    urls.dedup();
    let api = Api {
        store: store.clone(),
        evm: evm.clone(),
        node: Node::new(urls, search_time),
        progress: progress.clone(),
        first_height: args.first_height,
        max_lag: args.max_lag,
    };
    let limits = Limits {
        connections: args.max_connections,
        searches: args.max_searches,
        search_time,
        reply_time: Duration::from_secs(10),
        reply_bytes: 256 << 20,
    };
    let listener = tokio::net::TcpListener::bind(args.listen).await?;
    eprintln!("listening on {}", listener.local_addr()?);

    let server = Server::new(api, limits);
    if let Some(address) = args.metrics {
        let listener = tokio::net::TcpListener::bind(address).await?;
        tokio::spawn(server.clone().serve_metrics(listener));
    }

    let stop = Arc::new(AtomicBool::new(false));
    let node = args.node.clone();
    let seen = progress.clone();
    // Detached: it holds nothing that needs a clean end.
    std::thread::spawn(move || watch_height(&node, &seen));
    let indexed = store.clone();
    std::thread::spawn(move || evm::follow(&evm, &indexed));
    let tidied = store.clone();
    std::thread::spawn(move || tidy(&tidied));
    let ingest = {
        let stop = stop.clone();
        tokio::task::spawn_blocking(move || {
            let mut rpc = connect(&args.node, &stop)?;
            rpc.follow()?;
            let rpc = Reporting(rpc, progress.clone());
            let mut live: Box<dyn BlockSource + Send> = match args.stream {
                None => Box::new(rpc),
                Some(socket) => {
                    let url = args.node;
                    let open =
                        move || RpcSource::connect(&url, Options::default());
                    let confirm = Confirm::start(open, stop.clone());
                    recheck(&store, &confirm)?;
                    let chain_id = args.chain_id.clone();
                    let patience = Patience::default();
                    let stop = stop.clone();
                    Box::new(LiveSource::new(
                        rpc, socket, chain_id, patience, progress, confirm, stop,
                    ))
                }
            };
            let mut archive = connect(&archive_url, &stop)?;
            let mut config = Config::new(args.chain_id);
            config.first_height = args.first_height;
            config.history_blocks_per_second = args.blocks_per_second;
            let report = |e: &_| eprintln!("retrying: {e}");
            nibiru_search_backfill::run(
                &*store,
                &mut *live,
                &mut archive,
                &config,
                &stop,
                &report,
            )
        })
    };
    tokio::pin!(ingest);

    let mut terminate = signal(SignalKind::terminate())?;
    let served = tokio::select! {
        served = server.serve(listener) => served,
        // Stale answers would look current, so the whole service stops.
        ended = &mut ingest => return Ok(ended??),
        _ = tokio::signal::ctrl_c() => Ok(()),
        _ = terminate.recv() => Ok(()),
    };
    stop.store(true, Ordering::Relaxed);
    match tokio::time::timeout(STOP_TIME, ingest).await {
        Ok(ended) => ended??,
        // It waits for a node that does not answer. Blocks are stored whole or
        // not at all, so leaving now loses nothing.
        Err(_) => std::process::exit(i32::from(served.is_err())),
    }
    Ok(served?)
}

/// Confirms the newest stored blocks again. The process may have ended before
/// all of them were confirmed.
fn recheck<E: Engine>(
    store: &Store<E>,
    confirm: &Confirm,
) -> nibiru_search_types::Result<()> {
    let Some(&(first, last)) = store.coverage()?.last() else {
        return Ok(());
    };
    for height in first.max((last + 1).saturating_sub(MAX_UNCONFIRMED))..=last {
        confirm.add(&store.block(height)?.ok_or(
            nibiru_search_types::Error::NotCovered {
                from: height,
                to: height,
            },
        )?);
    }
    Ok(())
}

/// Waits for a node that is not up yet.
fn connect(
    url: &str,
    stop: &AtomicBool,
) -> nibiru_search_types::Result<RpcSource> {
    loop {
        match RpcSource::connect(url, Options::default()) {
            Err(e) if !stop.load(Ordering::Relaxed) => {
                eprintln!("connecting to {url}: {e}")
            }
            other => return other,
        }
        std::thread::sleep(Duration::from_secs(1));
    }
}

/// A source that also reports the heights it hears of. While the index follows
/// the chain, that is about every 100 ms.
struct Reporting<S>(S, Arc<Progress>);

impl<S: BlockSource> BlockSource for Reporting<S> {
    fn latest(&mut self) -> nibiru_search_types::Result<u64> {
        let latest = self.0.latest()?;
        self.1.saw(latest);
        Ok(latest)
    }

    fn fetch(
        &mut self,
        from: u64,
        max: usize,
    ) -> nibiru_search_types::Result<Vec<nibiru_search_types::BlockRecord>> {
        self.0.fetch(from, max)
    }
}

/// Keeps the chain's height for searches and `/health` while the live source
/// is busy with old blocks.
fn watch_height(url: &str, progress: &Progress) {
    let mut source = None;
    loop {
        if source.is_none() {
            source = RpcSource::connect(url, Options::default()).ok();
        }
        if let Some(Ok(latest)) = source.as_mut().map(|s| s.latest()) {
            progress.saw(latest);
        }
        std::thread::sleep(Duration::from_secs(2));
    }
}

/// Joins small index rows in the background, so that searches read fewer.
fn tidy<E: Engine>(store: &Store<E>) {
    loop {
        match store.tidy() {
            Ok(true) => continue,
            Ok(false) => {}
            Err(e) => eprintln!("tidying the index: {e}"),
        }
        std::thread::sleep(Duration::from_secs(10));
    }
}

#[cfg(test)]
#[path = "main_test.rs"]
mod tests;
