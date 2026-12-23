//! For tests only. Copies a Go localnet's chain into the stores of `nibirud`, so
//! that it can follow the chain from there.
//!
//!   seed TRACE GO_URL HOME
//!
//! TRACE is what `replay/export` recorded from genesis to the last block that
//! the Go node made on IAVL. At GO_URL the same node goes on with the flat store.
//! HOME has Go's `config/genesis.json`, and gets `rust-data`.
//!
//! The header after the trace still carries a hash of IAVL, which our
//! application cannot have. So this runs that one block too, and does not check
//! that hash. The node checks every hash from the next header on.
use std::path::Path;
use std::sync::{Arc, Mutex, PoisonError};

use anyhow::{anyhow, bail, Context, Result};
use nibiru_bft::{EvidencePool, TxLimits, TxPool, TxPoolGuard};
use nibiru_bft_state::{init_chain_state, Executor, Genesis, Store};
use nibiru_bft_types::proto::abci::ExecTxResult;
use nibiru_bft_types::{Block, BlockId, Bytes, Evidence, State, Vote};
use nibiru_node::{Config, NodeApp};
use nibiru_node_abci::abci::*;
use nibiru_node_abci::Application;
use nibiru_node_replay::{Phases, Start, Trace};
use nibiru_node_rpc::{ChainBackend, GoNode};
use nibiru_node_store::FlatStore;
use nibiru_node_types::{Batch, Error, Result as AppResult, StateStore};

/// Answers with what the Go node answered.
struct Recorded(Mutex<Option<ResponseFinalizeBlock>>);

fn unused<T>() -> AppResult<T> {
    Err(Error::Invalid("only the recorded blocks are here".into()))
}

impl Application for Recorded {
    fn info(&self, _: RequestInfo) -> AppResult<ResponseInfo> {
        unused()
    }
    fn query(&self, _: RequestQuery) -> AppResult<ResponseQuery> {
        unused()
    }
    fn check_tx(&self, _: RequestCheckTx) -> AppResult<ResponseCheckTx> {
        unused()
    }
    fn init_chain(&self, _: RequestInitChain) -> AppResult<ResponseInitChain> {
        unused()
    }
    fn finalize_block(
        &self,
        _: RequestFinalizeBlock,
    ) -> AppResult<ResponseFinalizeBlock> {
        let mut next = self.0.lock().unwrap_or_else(PoisonError::into_inner);
        next.take().map_or_else(unused, Ok)
    }
    fn commit(&self, _: RequestCommit) -> AppResult<ResponseCommit> {
        Ok(ResponseCommit::default())
    }
}

/// No transactions and no evidence of its own.
struct Nothing;

impl TxPool for Nothing {
    fn lock(&self) -> Box<dyn TxPoolGuard + '_> {
        Box::new(Nothing)
    }
    fn reap(&self, _: i64, _: i64) -> Vec<Bytes> {
        vec![]
    }
}

impl TxPoolGuard for Nothing {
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

impl EvidencePool for Nothing {
    fn pending(&self, _: i64) -> (Vec<Evidence>, i64) {
        (vec![], 0)
    }
    fn check(&self, _: &[Evidence]) -> nibiru_bft::Result<()> {
        Ok(())
    }
    fn update(&self, _: &State, _: &[Evidence]) {}
    fn report_conflicting_votes(&self, _: Vote, _: Vote) {}
}

fn executor(app: Arc<dyn Application>, store: &Arc<Store>) -> Executor {
    let (txs, evidence) = (Arc::new(Nothing), Arc::new(Nothing));
    Executor::new(app, store.clone(), txs, evidence, None)
}

fn batch(phases: Phases) -> Batch {
    let writes = phases.into_values().flatten();
    writes.map(|w| (w.state_key, w.value)).collect()
}

/// Stores a block of the Go node, with the commit that proves it.
fn save(go: &GoNode, store: &Store, height: i64) -> Result<(BlockId, Block)> {
    let lost = || format!("the Go node has no block {height}");
    let (id, block) = go.block(height)?.with_context(lost)?;
    let seen = go.commit(height)?.with_context(lost)?.commit;
    store.save_block(&block, &block.part_set(), &seen.into(), false)?;
    Ok((id, block))
}

fn main() -> Result<()> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let [trace, url, home] = &args[..] else {
        bail!("usage: seed TRACE GO_URL HOME");
    };
    let mut trace = Trace::open(trace)?;
    let go = GoNode::connect(url)?;
    let home = Path::new(home);
    let data = home.join("rust-data");
    std::fs::create_dir_all(data.join("app"))?;

    let names: Vec<&str> = trace.stores.iter().map(|s| &s[..]).collect();
    let flat = FlatStore::open(data.join("app/state"), &names)?;
    let Start::Genesis(genesis) = &trace.start else {
        bail!("the trace does not start at genesis");
    };
    let mut writes = batch(genesis.writes.clone());
    let file = std::fs::read(home.join("config/genesis.json"))?;
    let mut state = Genesis::from_json(&file)?.state;
    let first = go.meta(state.initial_height)?.context("no first block")?;
    state.version = first.header.version;
    let answer = ResponseInitChain {
        app_hash: first.header.app_hash,
        ..genesis.response.clone()
    };
    state = init_chain_state(state, &answer)?;
    let store = Arc::new(Store::open(&data.join("bft.redb"))?);
    store.save_state(&state)?;

    let recorded = Arc::new(Recorded(Mutex::new(None)));
    let replay = executor(recorded.clone(), &store);
    while let Some(block) = trace.next_block()? {
        let height = block.request.height;
        writes.extend(batch(block.writes));
        flat.commit(height as u64, std::mem::take(&mut writes))?;
        *recorded.0.lock().unwrap_or_else(PoisonError::into_inner) =
            Some(block.response);
        let (id, block) = save(&go, &store, height)?;
        state = replay.apply(&state, id, Arc::new(block))?;
    }

    let codes = std::fs::read_dir(trace.wasm_dir())?
        .map(|file| Ok(std::fs::read(file?.path())?))
        .collect::<Result<Vec<_>>>()?;
    let config = Config {
        wasm_dir: data.join("app/wasm"),
        min_gas_prices: vec![],
    };
    let app =
        NodeApp::from_store(flat, config, &codes).map_err(|e| anyhow!("{e}"))?;
    let (id, block) = save(&go, &store, state.last_block_height + 1)?;
    state =
        executor(Arc::new(app), &store).apply(&state, id, Arc::new(block))?;
    println!("seeded to height {}", state.last_block_height);
    Ok(())
}
