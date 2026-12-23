//! The application that consensus drives.

use std::panic::{catch_unwind, AssertUnwindSafe};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, MutexGuard};

use bytes::Bytes;
use nibiru_bft_proto::{types::Header, Timestamp};
use nibiru_node_abci::{abci::*, Application, SnapshotAdapter};
use nibiru_node_ante::Mode;
use nibiru_node_fees::{module_address, MinGasPrice};
use nibiru_node_store::{apply, FlatStore, Overlay, View};
use nibiru_node_types::{self as types, Batch, BlockCtx, StateStore};
use nibiru_node_wasm_host as wasm;

use crate::block::{
    block_ctx, consensus_params, header, set_consensus_params, Env,
};
use crate::modules::Modules;
use crate::snapshots::{self, NodeSnapshots};
use crate::steps::{check_modules, Block, Steps};
use crate::{genesis, genesis_contracts, QueryState, TxResult};

/// The stores that the Go node commits (`app/app.go`). All of them count for
/// the app hash, also those that this node leaves empty.
pub const STORES: [&str; 28] = [
    "08-wasm",
    "acc",
    "authz",
    "bank",
    "capability",
    "consensus",
    "crisis",
    "devgas",
    "distribution",
    "epochs",
    "evidence",
    "evm",
    "feegrant",
    "feeibc",
    "gov",
    "ibc",
    "icacontroller",
    "icahost",
    "inflation",
    "oracle",
    "params",
    "slashing",
    "staking",
    "sudo",
    "tokenfactory",
    "transfer",
    "upgrade",
    "wasm",
];

pub struct Config {
    /// Holds contract code and compiled modules. Only the node may write it.
    pub wasm_dir: PathBuf,
    /// Prices for transactions that enter the mempool.
    pub min_gas_prices: Vec<MinGasPrice>,
}

pub struct NodeApp {
    /// Shared with the snapshot adapter.
    store: Arc<FlatStore>,
    pub(crate) modules: Modules,
    steps: Steps,
    /// State from `init_chain` until the first block, which commits it.
    genesis: Mutex<Option<Genesis>>,
    /// Set by `finalize_block`, written by `commit`.
    staged: Mutex<Option<Staged>>,
    pub(crate) check: Mutex<Check>,
    snapshots: Option<NodeSnapshots>,
}

struct Genesis {
    initial_height: u64,
    batch: Batch,
}

struct Staged {
    height: u64,
    batch: Batch,
    app_hash: [u8; 32],
}

/// The last committed state plus the effects of the mempool's transactions.
pub(crate) struct Check {
    pub env: Env,
    /// The committed state that `state` lies on.
    pub view: Arc<View>,
    pub state: Overlay<Arc<View>>,
}

pub(crate) fn lock<T>(mutex: &Mutex<T>) -> types::Result<MutexGuard<'_, T>> {
    mutex
        .lock()
        .map_err(|_| types::Error::Store("an earlier call panicked".into()))
}

impl NodeApp {
    /// Opens the node's data under `dir`, or creates it.
    pub fn open(
        dir: &Path,
        min_gas_prices: Vec<MinGasPrice>,
    ) -> crate::Result<Self> {
        std::fs::create_dir_all(dir)
            .map_err(|e| crate::Error::Node(e.to_string()))?;
        let store = FlatStore::open(dir.join("state"), &STORES)?;
        Self::from_store(
            store,
            Config {
                wasm_dir: dir.join("wasm"),
                min_gas_prices,
            },
            &[],
        )
    }

    /// Starts from a store at any height, opened with [`STORES`]. `codes` are
    /// the contracts' Wasm files that `config.wasm_dir` does not hold yet.
    pub fn from_store(
        store: FlatStore,
        config: Config,
        codes: &[Vec<u8>],
    ) -> crate::Result<Self> {
        check_modules(&store.latest()?)?;
        Self::from_any_store(store, config, codes)
    }

    /// Also takes a state that still has Go's own modules, for tests of single
    /// recorded blocks.
    pub(crate) fn from_any_store(
        store: FlatStore,
        config: Config,
        codes: &[Vec<u8>],
    ) -> crate::Result<Self> {
        let wasm = wasm::Config {
            dir: config.wasm_dir,
            memory_cache_mib: 100,
            authority: wasm::encode_address(&module_address("gov")),
        };
        let modules = Modules::new(wasm, config.min_gas_prices)?;
        for code in codes {
            modules.wasm.restore_code(code)?;
        }
        let state = QueryState::open(&store, None)?;
        snapshots::check_codes(&modules.wasm, &*state.view)?;
        modules.wasm.load_pinned(&*state.view)?;
        let check = Mutex::new(Check::new(state, Batch::new())?);
        Ok(Self {
            store: Arc::new(store),
            modules,
            steps: Steps::default(),
            genesis: Mutex::default(),
            staged: Mutex::default(),
            check,
            snapshots: None,
        })
    }

    /// Serves and restores the snapshots in `dir`, and takes one every
    /// `interval` blocks, or none if that is 0. The newest `keep` stay.
    pub fn with_snapshots(
        mut self,
        dir: &Path,
        interval: u64,
        keep: usize,
    ) -> crate::Result<Self> {
        self.snapshots = Some(NodeSnapshots {
            adapter: Arc::new(SnapshotAdapter::open(dir)?),
            interval,
            keep,
        });
        Ok(self)
    }

    /// Goes on from the state that a snapshot just filled.
    fn start_restored(&self) -> crate::Result<()> {
        let state = QueryState::open(&self.store, None)?;
        check_modules(&*state.view)?;
        snapshots::check_codes(&self.modules.wasm, &*state.view)?;
        self.modules.wasm.load_pinned(&*state.view)?;
        *lock(&self.check)? = Check::new(state, Batch::new())?;
        Ok(())
    }

    /// The last committed height, the next one, and the state to run it on.
    fn next_block(&self) -> types::Result<(u64, u64, Overlay<Arc<View>>)> {
        let view = Arc::new(self.store.latest()?);
        let last = view.height();
        let mut state = Overlay::new(view);
        if last > 0 {
            return Ok((last, last + 1, state));
        }
        let genesis = lock(&self.genesis)?;
        let genesis = genesis.as_ref().ok_or_else(|| {
            types::Error::Invalid("a block before the genesis".into())
        })?;
        apply(genesis.batch.clone(), &mut state)?;
        Ok((0, genesis.initial_height, state))
    }

    /// The state and context in which to check a proposed block.
    fn proposal(
        &self,
        height: i64,
        time: Option<Timestamp>,
        proposer: Bytes,
    ) -> types::Result<(Env, Overlay<Arc<View>>)> {
        let (last_committed, _, state) = self.next_block()?;
        let chain_id = lock(&self.check)?.env.ctx.chain_id.clone().into();
        let proposed = Header {
            chain_id,
            height,
            time,
            proposer_address: proposer,
            ..Default::default()
        };
        Ok((
            Env::new(&state, block_ctx(&proposed)?, last_committed)?,
            state,
        ))
    }

    /// The committed state, with its height and app hash.
    pub fn store(&self) -> &Arc<FlatStore> {
        &self.store
    }
}

impl Check {
    fn new(committed: QueryState, pending: Batch) -> types::Result<Self> {
        let QueryState { ctx, view } = committed;
        let last_committed = view.height();
        let mut state = Overlay::new(view.clone());
        apply(pending, &mut state)?;
        Ok(Self {
            env: Env::new(&state, ctx, last_committed)?,
            view,
            state,
        })
    }
}

fn abci_events(events: Vec<types::Event>) -> Vec<Event> {
    let attribute = |(key, value)| EventAttribute {
        key,
        value,
        index: true,
    };
    events
        .into_iter()
        .map(|e| Event {
            r#type: e.kind,
            attributes: e.attributes.into_iter().map(attribute).collect(),
        })
        .collect()
}

impl Application for NodeApp {
    fn info(&self, _: RequestInfo) -> types::Result<ResponseInfo> {
        let height = self.store.height();
        let hash = if height > 0 {
            self.store.app_hash().to_vec()
        } else {
            vec![]
        };
        Ok(ResponseInfo {
            data: "Nibiru".into(),
            version: env!("CARGO_PKG_VERSION").into(),
            last_block_height: height as i64,
            last_block_app_hash: hash.into(),
            ..Default::default()
        })
    }

    fn query(&self, request: RequestQuery) -> types::Result<ResponseQuery> {
        Ok(self.answer(request))
    }

    fn check_tx(
        &self,
        request: RequestCheckTx,
    ) -> types::Result<ResponseCheckTx> {
        let recheck = request.r#type == CheckTxType::Recheck as i32;
        let mode = if recheck { Mode::Recheck } else { Mode::Check };
        let Check { env, state, .. } = &mut *lock(&self.check)?;
        let r = self.modules.run_tx(env, state, mode, &request.tx)?;
        if recheck && r.code != 0 {
            self.modules.forget_ethereum(&request.tx);
        }
        Ok(ResponseCheckTx {
            code: r.code,
            data: r.data.into(),
            log: r.log,
            gas_wanted: r.gas_wanted as i64,
            gas_used: r.gas_used as i64,
            events: abci_events(r.events),
            codespace: r.codespace,
            priority: r.priority,
            ..Default::default()
        })
    }

    fn init_chain(
        &self,
        request: RequestInitChain,
    ) -> types::Result<ResponseInitChain> {
        if self.store.height() > 0 {
            return Err(types::Error::Invalid(
                "the chain has already started".into(),
            ));
        }
        let view = Arc::new(self.store.latest()?);
        let mut state = Overlay::new(view.clone());
        if let Some(params) = &request.consensus_params {
            set_consensus_params(&mut state, params)?;
        }
        let sections = std::str::from_utf8(&request.app_state_bytes)
            .map_err(|e| types::Error::Invalid(format!("genesis: {e}")))?;
        genesis::init(&mut state, &self.modules.wasm, sections)
            .map_err(|e| types::Error::Invalid(format!("genesis: {e}")))?;
        let started = Header {
            chain_id: request.chain_id.into(),
            time: request.time,
            // Go's genesis has the height 0, unless the chain starts later.
            height: match request.initial_height {
                ..=1 => 0,
                later => later,
            },
            ..Default::default()
        };
        let ctx = block_ctx(&started)?;
        genesis_contracts::create(&mut state, &self.modules.wasm, &ctx)
            .map_err(|e| types::Error::Invalid(format!("genesis: {e}")))?;
        let batch = state.into_batch();
        *lock(&self.check)? =
            Check::new(QueryState { ctx, view }, batch.clone())?;
        let initial_height =
            u64::try_from(request.initial_height).unwrap_or(0).max(1);
        *lock(&self.genesis)? = Some(Genesis {
            initial_height,
            batch,
        });
        // The hash of nothing, as Go answers before the first commit. Leaving
        // out the validators and the consensus params accepts those of the
        // genesis file.
        Ok(ResponseInitChain {
            app_hash: nibiru_bft_types::merkle::sha256(b"").to_vec().into(),
            ..Default::default()
        })
    }

    /// Chooses the block's transactions. Any failure gives an empty block, so
    /// that this node still proposes.
    fn prepare_proposal(
        &self,
        r: RequestPrepareProposal,
    ) -> types::Result<ResponsePrepareProposal> {
        let run = || -> crate::Result<_> {
            let (env, mut state) =
                self.proposal(r.height, r.time, r.proposer_address)?;
            self.modules
                .choose_txs(&env, &mut state, r.txs, r.max_tx_bytes)
        };
        let txs =
            catch_unwind(AssertUnwindSafe(run)).unwrap_or_else(|_| Ok(vec![]));
        let txs = txs.unwrap_or_else(|e| {
            eprintln!("prepare proposal: {e}");
            vec![]
        });
        Ok(ResponsePrepareProposal { txs })
    }

    /// Rejects whatever is wrong with the proposal, which another node made.
    /// An error would stop this node, so it means a fault of our own.
    fn process_proposal(
        &self,
        r: RequestProcessProposal,
    ) -> types::Result<ResponseProcessProposal> {
        use response_process_proposal::ProposalStatus;
        let run = || -> types::Result<bool> {
            let (env, mut state) =
                self.proposal(r.height, r.time, r.proposer_address)?;
            self.modules
                .accepts(&env, &mut state, &r.txs)
                .map_err(|e| types::Error::Store(e.to_string()))
        };
        let status = match catch_unwind(AssertUnwindSafe(run)) {
            Ok(Ok(true)) => ProposalStatus::Accept,
            Ok(Err(
                fault @ (types::Error::Store(_) | types::Error::Pruned(_)),
            )) => return Err(fault),
            _ => ProposalStatus::Reject,
        };
        Ok(ResponseProcessProposal {
            status: status.into(),
        })
    }

    fn finalize_block(
        &self,
        request: RequestFinalizeBlock,
    ) -> types::Result<ResponseFinalizeBlock> {
        let header = request
            .header
            .ok_or_else(|| types::Error::Invalid("no header".into()))?;
        let ctx = block_ctx(&header)?;
        let height = ctx.height;

        let (last_committed, next, mut state) = self.next_block()?;
        if height != next || request.height != header.height {
            return Err(types::Error::Invalid(format!(
                "block {} (header {height}) where {next} is next",
                request.height
            )));
        }

        let failed = |e: crate::Error| types::Error::Store(e.to_string());
        let commit = request.decided_last_commit.unwrap_or_default();
        let block = Block {
            ctx: &ctx,
            header: &header,
            votes: &commit.votes,
            misbehavior: &request.misbehavior,
        };
        let begin = self
            .steps
            .begin_block(&self.modules, &mut state, &block)
            .map_err(failed)?;
        let mut env = Env::new(&state, ctx.clone(), last_committed)?;
        env.evm.header = Some(header.clone());
        let mut tx_results = Vec::with_capacity(request.txs.len());
        for tx in &request.txs {
            let r =
                self.modules
                    .run_tx(&mut env, &mut state, Mode::Deliver, tx)?;
            self.modules.forget_ethereum(tx);
            tx_results.push(exec_result(r));
        }

        let (mut end, validator_updates) = self
            .steps
            .end_block(&self.modules, &mut state, &block)
            .map_err(failed)?;
        end.extend(crate::evm::end(&mut state, &env.evm).map_err(failed)?);
        end.extend(
            self.steps
                .finish_block(&self.modules, &mut state, &block)
                .map_err(failed)?,
        );
        let mut events = phase_events(begin, "BeginBlock");
        events.extend(phase_events(end, "EndBlock"));

        // Consensus needs the app hash now and saves this response before it
        // calls `commit`, so nothing may reach the disk yet.
        let consensus_param_updates = consensus_params(&state)?;
        let batch = state.into_batch();
        let app_hash = self.store.next_app_hash(height, &batch)?;
        *lock(&self.staged)? = Some(Staged {
            height,
            batch,
            app_hash,
        });
        Ok(ResponseFinalizeBlock {
            events,
            tx_results,
            validator_updates,
            consensus_param_updates,
            app_hash: app_hash.to_vec().into(),
            ..Default::default()
        })
    }

    fn commit(&self, _: RequestCommit) -> types::Result<ResponseCommit> {
        let staged = lock(&self.staged)?.take().ok_or_else(|| {
            types::Error::Invalid("commit without a finalized block".into())
        })?;
        if self.store.commit(staged.height, staged.batch)? != staged.app_hash {
            let at = staged.height;
            return Err(types::Error::Store(format!(
                "another app hash at height {at}"
            )));
        }
        *lock(&self.genesis)? = None;
        let state = QueryState::open(&self.store, None)?;
        *lock(&self.check)? = Check::new(state, Batch::new())?;
        if let Some(snapshots) = &self.snapshots {
            snapshots.after_block(&self.store, &self.modules.wasm)?;
        }
        Ok(ResponseCommit::default())
    }

    fn list_snapshots(
        &self,
        _: RequestListSnapshots,
    ) -> types::Result<ResponseListSnapshots> {
        let snapshots = self.snapshots.as_ref();
        Ok(snapshots.map(|s| s.adapter.list()).unwrap_or_default())
    }

    fn load_snapshot_chunk(
        &self,
        request: RequestLoadSnapshotChunk,
    ) -> types::Result<ResponseLoadSnapshotChunk> {
        let snapshots = self.snapshots.as_ref();
        let chunk = snapshots.map(|s| s.adapter.load_chunk(request));
        Ok(chunk.unwrap_or_default())
    }

    fn offer_snapshot(
        &self,
        request: RequestOfferSnapshot,
    ) -> types::Result<ResponseOfferSnapshot> {
        Ok(match &self.snapshots {
            Some(s) => s.adapter.offer(request, &self.store),
            None => ResponseOfferSnapshot {
                result: response_offer_snapshot::Result::Abort.into(),
            },
        })
    }

    fn apply_snapshot_chunk(
        &self,
        request: RequestApplySnapshotChunk,
    ) -> types::Result<ResponseApplySnapshotChunk> {
        use response_apply_snapshot_chunk::Result as Applied;
        let abort = ResponseApplySnapshotChunk {
            result: Applied::Abort.into(),
            ..Default::default()
        };
        let Some(snapshots) = &self.snapshots else {
            return Ok(abort);
        };
        let answer =
            snapshots
                .adapter
                .apply_chunk(request, &self.store, |items| {
                    snapshots::read_codes(&self.modules.wasm, items)
                });
        let done =
            answer.result == Applied::Accept as i32 && self.store.height() > 0;
        if done {
            // The records are committed. Without their code this node must not
            // run, and it refuses to start again.
            if let Err(e) = self.start_restored() {
                eprintln!("the restored state cannot be used: {e}");
                return Ok(abort);
            }
        }
        Ok(answer)
    }
}

/// Marks a block's own events with the part of the block, as Go does.
fn phase_events(events: Vec<types::Event>, mode: &str) -> Vec<Event> {
    let mut events = abci_events(events);
    for event in &mut events {
        event.attributes.push(EventAttribute {
            key: "mode".into(),
            value: mode.into(),
            index: false,
        });
    }
    events
}

fn exec_result(r: TxResult) -> ExecTxResult {
    ExecTxResult {
        code: r.code,
        data: r.data.into(),
        log: r.log,
        gas_wanted: r.gas_wanted as i64,
        gas_used: r.gas_used as i64,
        events: abci_events(r.events),
        codespace: r.codespace,
        ..Default::default()
    }
}

impl QueryState {
    pub(crate) fn open(
        store: &FlatStore,
        height: Option<u64>,
    ) -> types::Result<Self> {
        let view = match height {
            Some(height) => store.at(height)?,
            None => store.latest()?,
        };
        let height = view.height();
        // Without staking parameters no header is kept, and the time is unknown.
        let ctx = match header(&view, height)? {
            Some(header) => block_ctx(&header)?,
            None => BlockCtx {
                height,
                ..Default::default()
            },
        };
        Ok(Self {
            ctx,
            view: Arc::new(view),
        })
    }
}
