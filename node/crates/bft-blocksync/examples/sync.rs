//! `sync GENESIS HEIGHT ADDR...` fetches the blocks up to HEIGHT from peers and
//! prints the seconds it took. `testdata/bench.py` compares it with Go.

use std::error::Error;
use std::sync::Arc;
use std::time::{Duration, Instant};

use nibiru_bft::{EvidencePool, TxLimits, TxPool, TxPoolGuard};
use nibiru_bft_blocksync::{follow, CHANNEL};
use nibiru_bft_crypto::PrivateKey;
use nibiru_bft_p2p::{
    ConnConfig, NetAddress, NodeId, NodeInfo, SwitchBuilder, SwitchConfig,
};
use nibiru_bft_state::{init_chain_state, Executor, Genesis, Store};
use nibiru_bft_types::proto::abci::*;
use nibiru_bft_types::{Bytes, Evidence, State, Vote};
use nibiru_node_abci::Application;

/// Go's `BaseApplication`: accepts everything and keeps nothing.
struct Nothing;

type AppResult<T> = Result<T, nibiru_node_types::Error>;

impl Application for Nothing {
    fn info(&self, _: RequestInfo) -> AppResult<ResponseInfo> {
        Ok(Default::default())
    }
    fn query(&self, _: RequestQuery) -> AppResult<ResponseQuery> {
        Ok(Default::default())
    }
    fn check_tx(&self, _: RequestCheckTx) -> AppResult<ResponseCheckTx> {
        Ok(Default::default())
    }
    fn init_chain(&self, _: RequestInitChain) -> AppResult<ResponseInitChain> {
        Ok(Default::default())
    }
    fn finalize_block(
        &self,
        block: RequestFinalizeBlock,
    ) -> AppResult<ResponseFinalizeBlock> {
        Ok(ResponseFinalizeBlock {
            tx_results: vec![Default::default(); block.txs.len()],
            ..Default::default()
        })
    }
    fn commit(&self, _: RequestCommit) -> AppResult<ResponseCommit> {
        Ok(Default::default())
    }
}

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

#[tokio::main]
async fn main() -> Result<(), Box<dyn Error + Send + Sync>> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let [genesis, height, peers @ ..] = &args[..] else {
        return Err("usage: sync GENESIS HEIGHT ADDR...".into());
    };
    let height: i64 = height.parse()?;
    let genesis = Genesis::from_json(&std::fs::read(genesis)?)?;
    let state = init_chain_state(genesis.state, &Default::default())?;

    let dir = tempfile::tempdir()?;
    let store = Arc::new(Store::open(&dir.path().join("bft.redb"))?);
    store.save_state(&state)?;
    let nothing = Arc::new(Nothing);
    let executor = Arc::new(Executor::new(
        nothing.clone(),
        store.clone(),
        nothing.clone(),
        nothing,
        None,
    ));

    let key = PrivateKey::generate();
    let id = NodeId::from(key.public());
    let listen = "tcp://127.0.0.1:26656";
    let info = NodeInfo::new(id, &state.chain_id, "bench", listen);
    let config = SwitchConfig {
        conn: ConnConfig {
            send_rate: 0,
            recv_rate: 0,
            ..Default::default()
        },
        allow_duplicate_ip: true,
        ..Default::default()
    };
    let mut builder = SwitchBuilder::new(config, key, info);
    let events = builder.register(&[CHANNEL], 100)?;
    let (switch, _) = builder.start(None).await?;

    let run = follow(events, switch.clone(), store.clone(), executor, state);
    let started = Instant::now();
    let running = tokio::spawn(run);
    for peer in peers {
        switch.dial(NetAddress::resolve(peer).await?).await?;
    }
    while store.height()? < height {
        if running.is_finished() {
            running.await??;
            return Err("stopped early".into());
        }
        tokio::time::sleep(Duration::from_millis(1)).await;
    }
    println!("{:.3}", started.elapsed().as_secs_f64());
    switch.stop().await;
    running.await?
}
