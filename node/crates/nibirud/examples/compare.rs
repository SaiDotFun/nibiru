//! For tests only. Runs the blocks of a trace from FROM on in our application,
//! starting on Go's records, and prints each result and record that differs.
//!
//!   compare TRACE FROM
//!
//! It ends with 1 if anything differs, apart from the record that Go's IBC
//! module writes in every block.
use std::path::Path;

use anyhow::{anyhow, bail, Context, Result};
use nibiru_node::{Config, NodeApp};
use nibiru_node_abci::Application;
use nibiru_node_replay::*;
use nibiru_node_store::FlatStore;
use nibiru_node_types::StateStore;
use tempfile::TempDir;

struct Ours {
    dir: TempDir,
    starts: usize,
    app: Option<NodeApp>,
}

impl Node for Ours {
    fn start(
        &mut self,
        stores: &[String],
        height: u64,
        records: &Records,
        wasm: &Path,
    ) -> Result<()> {
        self.starts += 1;
        let dir = self.dir.path().join(self.starts.to_string());
        std::fs::create_dir(&dir)?;
        let stores: Vec<&str> = stores.iter().map(|s| &s[..]).collect();
        let store = FlatStore::open(dir.join("state"), &stores)?;
        let all = records.iter().map(|(k, v)| (k.clone(), Some(v.clone())));
        store.commit(height, all.collect())?;
        let codes = std::fs::read_dir(wasm)?
            .map(|file| Ok(std::fs::read(file?.path())?))
            .collect::<Result<Vec<_>>>()?;
        let config = Config {
            wasm_dir: dir.join("wasm"),
            min_gas_prices: vec![],
        };
        let app = NodeApp::from_store(store, config, &codes);
        self.app = Some(app.map_err(|e| anyhow!("{e}"))?);
        Ok(())
    }

    fn app(&self) -> &dyn Application {
        self.app.as_ref().expect("started")
    }

    fn records(&self) -> Result<Records> {
        let app = self.app.as_ref().context("not started")?;
        let height = app.info(Default::default())?.last_block_height;
        let state = app.state_at(Some(height as u64)).map_err(|e| anyhow!("{e}"))?;
        read_all(&*state.view)
    }
}

fn main() -> Result<()> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let [trace, from] = &args[..] else {
        bail!("usage: compare TRACE FROM");
    };
    let options = Options {
        from: Some(from.parse()?),
        keep_going: true,
        intended: &[IBC_LOCALHOST_CLIENT],
        ..Default::default()
    };
    let mut ours = Ours {
        dir: tempfile::tempdir()?,
        starts: 0,
        app: None,
    };
    let trace = Trace::open(trace)?;
    let report = replay(trace, &mut ours, &options, |d| println!("{d:?}"))?;
    let Report {
        blocks, equal, txs, ..
    } = report;
    println!("{equal} of {blocks} blocks equal, {txs} transactions");
    if equal < blocks || blocks == 0 {
        bail!("the application differs from Go");
    }
    Ok(())
}
