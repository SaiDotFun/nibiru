//! What operators watch, with the names, labels and settings of the Go node,
//! so that the same dashboards and alerts work for both.

use std::convert::Infallible;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::Duration;

use http_body_util::Full;
use hyper::body::Bytes;
use hyper::header::CONTENT_TYPE;
use hyper::server::conn::http1;
use hyper::service::service_fn;
use hyper::Response;
use hyper_util::rt::TokioIo;
use nibiru_bft_mempool::Pool;
use nibiru_bft_p2p::Switch;
use nibiru_bft_state::{BlockRun, Store};
use nibiru_bft_types::{BlockIdFlag, Evidence, State};
use prometheus::{
    linear_buckets, Encoder, GaugeVec, Histogram, HistogramOpts, HistogramVec,
    IntCounter, IntGauge, IntGaugeVec, Opts, Registry, TextEncoder,
    DEFAULT_BUCKETS, TEXT_FORMAT,
};
use serde::Deserialize;
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::broadcast::{self, error::RecvError};
use tokio::task::JoinSet;
use tokio::time::{sleep, timeout};

use crate::Result;

/// The most time for one client, from its connection to the last byte.
const CLIENT_TIME: Duration = Duration::from_secs(10);

/// What Go's `ExponentialBucketsRange(0.1, 100, 8)` gives, to the last digit,
/// because the limits are labels. On arm64 Go's compiler joins a multiplication
/// and an addition into one step, which rounds once, so the last digits differ.
#[cfg(target_arch = "aarch64")]
const ROUND_BUCKETS: [f64; 8] = [
    0.1,
    0.26826957952797253,
    0.7196856730011518,
    1.9306977288832496,
    5.179474679231209,
    13.894954943731367,
    37.27593720314937,
    99.99999999999991,
];
#[cfg(not(target_arch = "aarch64"))]
const ROUND_BUCKETS: [f64; 8] = [
    0.1,
    0.2682695795279726,
    0.7196856730011522,
    1.9306977288832508,
    5.1794746792312125,
    13.894954943731381,
    37.27593720314942,
    100.00000000000006,
];

/// Go's `[instrumentation]` section.
#[derive(Clone, Debug, Deserialize)]
#[serde(default)]
pub struct Settings {
    pub prometheus: bool,
    /// Without a host, on every IPv4 address.
    pub prometheus_listen_addr: String,
    /// More of them wait. 0 is no limit.
    pub max_open_connections: usize,
    pub namespace: String,
}

impl Default for Settings {
    fn default() -> Self {
        Self {
            prometheus: false,
            prometheus_listen_addr: ":26660".into(),
            max_open_connections: 3,
            namespace: "cometbft".into(),
        }
    }
}

pub struct Metrics {
    registry: Registry,
    /// What is read only when somebody asks. Also held while a block is
    /// recorded, so that an answer shows one block and not parts of two.
    live: Mutex<Live>,
    syncing: Arc<AtomicBool>,
    /// This validator, once it takes part in consensus.
    me: Mutex<Option<String>>,

    height: IntGauge,
    latest_block_height: IntGauge,
    pub rounds: IntGauge,
    pub round_duration_seconds: Histogram,
    pub step_duration_seconds: HistogramVec,
    pub quorum_prevote_delay: GaugeVec,
    pub full_prevote_delay: GaugeVec,
    validators: IntGauge,
    validators_power: IntGauge,
    validator_power: IntGaugeVec,
    validator_last_signed_height: IntGaugeVec,
    validator_missed_blocks: IntGaugeVec,
    missing_validators: IntGauge,
    missing_validators_power: IntGauge,
    byzantine_validators: IntGauge,
    byzantine_validators_power: IntGauge,
    block_interval_seconds: Histogram,
    num_txs: IntGauge,
    total_txs: IntGauge,
    block_size_bytes: IntGauge,
    block_syncing: IntGauge,
    pub state_syncing: IntGauge,
    peers: IntGauge,
    mempool_size: IntGauge,
    mempool_size_bytes: IntGauge,
    failed_txs: IntCounter,
    block_processing_time: Histogram,
}

#[derive(Default)]
struct Live {
    switch: Option<Switch>,
    txs: Option<Arc<Pool>>,
}

impl Metrics {
    pub fn new(namespace: &str, chain_id: &str) -> Result<Self> {
        let registry = Registry::new();
        let opts = |subsystem: &str, name: &str, help: &str| {
            Opts::new(name, help)
                .namespace(namespace)
                .subsystem(subsystem)
                .const_label("chain_id", chain_id)
        };
        let gauge = |subsystem, name, help| -> Result<_> {
            let gauge = IntGauge::with_opts(opts(subsystem, name, help))?;
            registry.register(Box::new(gauge.clone()))?;
            Ok(gauge)
        };
        let of_validator = |name, help| -> Result<_> {
            let opts = opts("consensus", name, help);
            let gauges = IntGaugeVec::new(opts, &["validator_address"])?;
            registry.register(Box::new(gauges.clone()))?;
            Ok(gauges)
        };
        let of_proposer = |name, help| -> Result<_> {
            let opts = opts("consensus", name, help);
            let gauges = GaugeVec::new(opts, &["proposer_address"])?;
            registry.register(Box::new(gauges.clone()))?;
            Ok(gauges)
        };
        let step_duration_seconds = HistogramVec::new(
            HistogramOpts {
                common_opts: opts(
                    "consensus",
                    "step_duration_seconds",
                    "Histogram of durations for each step in the consensus \
                     protocol.",
                ),
                buckets: ROUND_BUCKETS.to_vec(),
            },
            &["step"],
        )?;
        registry.register(Box::new(step_duration_seconds.clone()))?;
        let histogram = |subsystem, name, help, buckets| -> Result<_> {
            let common_opts = opts(subsystem, name, help);
            let histogram = Histogram::with_opts(HistogramOpts {
                common_opts,
                buckets,
            })?;
            registry.register(Box::new(histogram.clone()))?;
            Ok(histogram)
        };
        let failed_txs = IntCounter::with_opts(opts(
            "mempool",
            "failed_txs",
            "FailedTxs defines the number of failed transactions. These are \
             transactions that failed to make it into the mempool because they \
             were deemed invalid. metrics:Number of failed transactions.",
        ))?;
        registry.register(Box::new(failed_txs.clone()))?;
        Ok(Self {
            height: gauge("consensus", "height", "Height of the chain.")?,
            latest_block_height: gauge(
                "consensus",
                "latest_block_height",
                "The latest block height.",
            )?,
            rounds: gauge("consensus", "rounds", "Number of rounds.")?,
            round_duration_seconds: histogram(
                "consensus",
                "round_duration_seconds",
                "Histogram of round duration.",
                ROUND_BUCKETS.to_vec(),
            )?,
            step_duration_seconds,
            quorum_prevote_delay: of_proposer(
                "quorum_prevote_delay",
                "Interval in seconds between the proposal timestamp and the \
                 timestamp of the earliest prevote that achieved a quorum.",
            )?,
            full_prevote_delay: of_proposer(
                "full_prevote_delay",
                "Interval in seconds between the proposal timestamp and the \
                 timestamp of the latest prevote in a round where all \
                 validators voted.",
            )?,
            validators: gauge(
                "consensus",
                "validators",
                "Number of validators.",
            )?,
            validators_power: gauge(
                "consensus",
                "validators_power",
                "Total power of all validators.",
            )?,
            validator_power: of_validator(
                "validator_power",
                "Power of a validator.",
            )?,
            validator_last_signed_height: of_validator(
                "validator_last_signed_height",
                "Last height signed by this validator if the node is a \
                 validator.",
            )?,
            validator_missed_blocks: of_validator(
                "validator_missed_blocks",
                "Amount of blocks missed per validator.",
            )?,
            missing_validators: gauge(
                "consensus",
                "missing_validators",
                "Number of validators who did not sign.",
            )?,
            missing_validators_power: gauge(
                "consensus",
                "missing_validators_power",
                "Total power of the missing validators.",
            )?,
            byzantine_validators: gauge(
                "consensus",
                "byzantine_validators",
                "Number of validators who tried to double sign.",
            )?,
            byzantine_validators_power: gauge(
                "consensus",
                "byzantine_validators_power",
                "Total power of the byzantine validators.",
            )?,
            block_interval_seconds: histogram(
                "consensus",
                "block_interval_seconds",
                "Time between this and the last block.",
                DEFAULT_BUCKETS.to_vec(),
            )?,
            num_txs: gauge("consensus", "num_txs", "Number of transactions.")?,
            total_txs: gauge(
                "consensus",
                "total_txs",
                "Total number of transactions.",
            )?,
            block_size_bytes: gauge(
                "consensus",
                "block_size_bytes",
                "Size of the block.",
            )?,
            block_syncing: gauge(
                "blocksync",
                "syncing",
                "1 while peers have more blocks to sync or there are no \
                 peers, else 0. A Go node shows 1 until consensus starts.",
            )?,
            state_syncing: gauge(
                "statesync",
                "syncing",
                "Whether or not a node is state syncing. 1 if yes, 0 if no.",
            )?,
            peers: gauge("p2p", "peers", "Number of peers.")?,
            mempool_size: gauge(
                "mempool",
                "size",
                "Number of uncommitted transactions in the mempool.",
            )?,
            mempool_size_bytes: gauge(
                "mempool",
                "size_bytes",
                "Total size of the mempool in bytes.",
            )?,
            failed_txs,
            block_processing_time: histogram(
                "state",
                "block_processing_time",
                "Time spent processing FinalizeBlock",
                linear_buckets(1.0, 10.0, 10)?,
            )?,
            live: Mutex::default(),
            syncing: Arc::new(true.into()),
            me: Mutex::default(),
            registry,
        })
    }

    /// Where to read peers and waiting transactions from now on.
    pub fn read_from(&self, switch: &Switch, txs: Option<Arc<Pool>>) {
        *self.live() = Live {
            switch: Some(switch.clone()),
            txs,
        };
    }

    /// From now on, blocks show whether the validator `address` signed.
    pub fn set_validator(&self, address: &[u8]) {
        let address = hex::encode_upper(address);
        *self.me.lock().unwrap_or_else(PoisonError::into_inner) = Some(address);
    }

    /// Whether the node still catches up. Starts as true.
    pub fn block_syncing(&self) -> Arc<AtomicBool> {
        self.syncing.clone()
    }

    /// Where the chain stands before the first block that this node runs.
    pub fn start_at(&self, state: &State) {
        let last = state.last_block_height;
        self.latest_block_height.set(last);
        self.height.set(state.initial_height.max(last + 1));
    }

    /// Records every block until the feed or the node ends.
    pub async fn watch_blocks(
        self: Arc<Self>,
        mut blocks: broadcast::Receiver<Arc<BlockRun>>,
        store: Arc<Store>,
    ) {
        loop {
            match blocks.recv().await {
                Ok(run) => match store.meta(run.block.block.header.height) {
                    Ok(meta) => {
                        self.record(&run, meta.map_or(0, |m| m.block_size));
                    }
                    Err(err) => tracing::error!(%err, "no metrics of a block"),
                },
                Err(RecvError::Lagged(blocks)) => {
                    tracing::warn!(
                        blocks,
                        "left some blocks out of the metrics"
                    );
                }
                Err(RecvError::Closed) => return,
            }
        }
    }

    fn record(&self, run: &BlockRun, size: i64) {
        let _live = self.live();
        let (block, before) = (&run.block.block, &run.before);
        let height = block.header.height;
        self.height.set(height + 1);
        self.latest_block_height.set(height);
        self.validators
            .set(before.validators.validators().len() as i64);
        self.validators_power
            .set(before.validators.total_voting_power());

        let me = self.me.lock().unwrap_or_else(PoisonError::into_inner);
        let me = me.clone();
        let (mut missing, mut missing_power) = (0, 0);
        // The first block has no commit of a block before it.
        if height > before.initial_height {
            let signers = before.last_validators.validators();
            for (validator, sig) in
                signers.iter().zip(&block.last_commit.signatures)
            {
                if sig.flag == BlockIdFlag::Absent {
                    missing += 1;
                    missing_power += validator.voting_power;
                }
                let address = hex::encode_upper(&validator.address);
                if me.as_ref() != Some(&address) {
                    continue;
                }
                let me = &[address.as_str()];
                self.validator_power
                    .with_label_values(me)
                    .set(validator.voting_power);
                // Shown from the start, so that the first miss is a change.
                let missed = self.validator_missed_blocks.with_label_values(me);
                if sig.flag == BlockIdFlag::Commit {
                    self.validator_last_signed_height
                        .with_label_values(me)
                        .set(height);
                } else {
                    missed.inc();
                }
            }
        }
        self.missing_validators.set(missing);
        self.missing_validators_power.set(missing_power);

        let (mut byzantine, mut byzantine_power) = (0, 0);
        for evidence in &block.evidence {
            let Evidence::DuplicateVote(votes) = evidence else {
                continue;
            };
            let address = &votes.vote_a.validator_address;
            if let Some((_, v)) = before.validators.get_by_address(address) {
                byzantine += 1;
                byzantine_power += v.voting_power;
            }
        }
        self.byzantine_validators.set(byzantine);
        self.byzantine_validators_power.set(byzantine_power);

        if before.last_block_height > 0 {
            let nanos = block.header.time.unix_nanos()
                - before.last_block_time.unix_nanos();
            self.block_interval_seconds.observe(nanos as f64 / 1e9);
        }
        self.num_txs.set(block.txs.len() as i64);
        self.total_txs.add(block.txs.len() as i64);
        self.block_size_bytes.set(size);
        self.block_processing_time
            .observe(run.finalize_time.as_secs_f64() * 1e3);
    }

    /// The answer to a client, in the text format of Prometheus.
    fn text(&self) -> Result<Vec<u8>> {
        let live = self.live();
        self.block_syncing
            .set(self.syncing.load(Ordering::Relaxed).into());
        if let Some(switch) = &live.switch {
            self.peers.set(switch.peers().len() as i64);
        }
        if let Some(txs) = &live.txs {
            let (count, bytes) = txs.size();
            self.mempool_size.set(count as i64);
            self.mempool_size_bytes.set(bytes as i64);
            let new = txs.failed().saturating_sub(self.failed_txs.get());
            self.failed_txs.inc_by(new);
        }
        let mut text = Vec::new();
        TextEncoder::new().encode(&self.registry.gather(), &mut text)?;
        Ok(text)
    }

    fn live(&self) -> MutexGuard<'_, Live> {
        self.live.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Answers clients until the result is dropped or shut down. If the address
    /// cannot be used, the node runs without this, like Go.
    pub async fn serve(self: Arc<Self>, settings: &Settings) -> JoinSet<()> {
        let mut server = JoinSet::new();
        if !settings.prometheus {
            return server;
        }
        let addr = &settings.prometheus_listen_addr;
        let host = if addr.starts_with(':') { "0.0.0.0" } else { "" };
        match TcpListener::bind(format!("{host}{addr}")).await {
            Ok(listener) => {
                let most = match settings.max_open_connections {
                    0 => usize::MAX,
                    most => most,
                };
                server.spawn(accept(listener, most, self));
            }
            Err(err) => tracing::error!(addr, %err, "cannot serve metrics"),
        }
        server
    }
}

async fn accept(listener: TcpListener, most: usize, metrics: Arc<Metrics>) {
    let mut open = JoinSet::new();
    loop {
        tokio::select! {
            accepted = listener.accept(), if open.len() < most => {
                match accepted {
                    Ok((client, _)) => {
                        let answer = answer(client, metrics.clone());
                        open.spawn(timeout(CLIENT_TIME, answer));
                    }
                    // Out of file descriptors, or the client has left.
                    Err(_) => sleep(Duration::from_millis(100)).await,
                }
            }
            Some(_) = open.join_next() => {}
        }
    }
}

/// Like Go, answers every path with the metrics.
async fn answer(client: TcpStream, metrics: Arc<Metrics>) {
    let service = service_fn(|_| async {
        let response = match metrics.text() {
            Ok(text) => Response::builder()
                .header(CONTENT_TYPE, TEXT_FORMAT)
                .body(Full::new(Bytes::from(text))),
            Err(err) => Response::builder()
                .status(500)
                .body(Full::new(Bytes::from(err.to_string()))),
        };
        Ok::<_, Infallible>(response.expect("the parts are constants"))
    });
    // One request each, so that idle clients do not use up the connections. An
    // error concerns only this client.
    let _ = http1::Builder::new()
        .keep_alive(false)
        .serve_connection(TokioIo::new(client), service)
        .await;
}

#[cfg(test)]
#[path = "metrics_test.rs"]
mod metrics_test;
