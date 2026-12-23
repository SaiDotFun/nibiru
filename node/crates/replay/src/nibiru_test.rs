//! Repeats the chains of `testdata/chains` on the Rust node. Each block must give
//! the records, codes, gas and events that the Go node recorded.

use std::fs::{self, File};
use std::path::{Path, PathBuf};

use anyhow::{Context, Result};
use flate2::read::GzDecoder;
use nibiru_node::{Config, NodeApp};
use nibiru_node_abci::Application;
use nibiru_node_store::FlatStore;
use nibiru_node_types::{Batch, StateStore};
use tempfile::TempDir;

use crate::{
    read_all, replay, Node, Options, Records, Trace, GO_PANIC, GO_SOURCE,
    IBC_LOCALHOST_CLIENT,
};

/// The Rust node, in a temporary directory.
struct Nibiru {
    app: Option<NodeApp>,
    dir: TempDir,
}

impl Nibiru {
    fn running(&self) -> &NodeApp {
        self.app.as_ref().expect("replay starts the node first")
    }
}

impl Node for Nibiru {
    fn start(
        &mut self,
        stores: &[String],
        height: u64,
        records: &Records,
        wasm: &Path,
    ) -> Result<()> {
        // The old application holds the database and the Wasm directory open.
        self.app = None;
        self.dir = tempfile::tempdir()?;
        let codes = fs::read_dir(wasm)?
            .map(|file| Ok(fs::read(file?.path())?))
            .collect::<Result<Vec<_>>>()?;
        let stores: Vec<&str> = stores.iter().map(|s| &s[..]).collect();
        let store = FlatStore::open(self.dir.path().join("state"), &stores)?;
        let all: Batch = records
            .iter()
            .map(|(k, v)| (k.clone(), Some(v.clone())))
            .collect();
        store.commit(height, all)?;
        let config = Config {
            wasm_dir: self.dir.path().join("wasm"),
            min_gas_prices: vec![],
        };
        let app = NodeApp::from_store(store, config, &codes)
            .map_err(|e| anyhow::anyhow!("{e}"))
            .with_context(|| format!("start at height {height}"))?;
        self.app = Some(app);
        Ok(())
    }

    fn app(&self) -> &dyn Application {
        self.running()
    }

    fn records(&self) -> Result<Records> {
        read_all(&self.running().store().latest()?)
    }
}

fn unpack(from: &Path, to: PathBuf) {
    let file = File::open(from).unwrap();
    let mut to = File::create(to).unwrap();
    std::io::copy(&mut GzDecoder::new(file), &mut to).unwrap();
}

/// Runs a chain from the first block in which its modules are contracts, on the
/// node's own state. `places` are the heights at which an error text of Go names
/// its source, once per phase, and `panics` those at which Go panics.
fn check(name: &str, from: u64, blocks: u64, places: &[u64], panics: &[u64]) {
    let chains = Path::new(env!("CARGO_MANIFEST_DIR")).join("testdata/chains");
    let dir = tempfile::tempdir().unwrap();
    unpack(
        &chains.join(format!("{name}.bin.gz")),
        dir.path().join("trace.bin"),
    );
    fs::create_dir(dir.path().join("wasm")).unwrap();
    for file in fs::read_dir(chains.join("wasm")).unwrap() {
        let file = file.unwrap().path();
        let to = dir.path().join("wasm").join(file.file_stem().unwrap());
        unpack(&file, to);
    }

    let options = Options {
        from: Some(from),
        keep_going: true,
        own_state: true,
        intended: &[IBC_LOCALHOST_CLIENT, GO_SOURCE, GO_PANIC],
    };
    let mut node = Nibiru {
        app: None,
        dir: tempfile::tempdir().unwrap(),
    };
    let mut found = vec![];
    let trace = Trace::open(dir.path()).unwrap();
    let report =
        replay(trace, &mut node, &options, |d| found.push(d.to_string()))
            .unwrap();
    assert!(
        found.is_empty(),
        "{name}: {} differences from Go, the first ones:\n{}",
        found.len(),
        found[..found.len().min(10)].join("\n")
    );
    assert_eq!((report.blocks, report.equal), (blocks, blocks));
    let at = |what| report.intended.get(what).cloned().unwrap_or_default();
    assert_eq!(at(GO_SOURCE), places);
    assert_eq!(at(GO_PANIC), panics);
}

#[test]
fn messages_of_system_contracts() {
    // Refused messages, and from 195 to 199 a hooks contract without hooks.
    let places = [
        173, 190, 192, 194, 195, 195, 196, 196, 197, 197, 198, 198, 199, 201,
        205,
    ];
    // Go has no route for evidence and panics.
    check("contracts", 64, 145, &places, &[132]);
}

#[test]
fn ends_of_epochs() {
    check("mint", 51, 151, &[], &[]);
}

#[test]
fn a_contract_with_calls_for_each_block() {
    // The plan itself fails at the end of 74 and up to the start of 79.
    let places = [74, 75, 75, 76, 76, 77, 77, 78, 78, 79];
    check("hooks", 51, 49, &places, &[]);
}

#[test]
fn staking_messages_and_validator_changes() {
    check("staking", 62, 77, &[], &[]);
}
