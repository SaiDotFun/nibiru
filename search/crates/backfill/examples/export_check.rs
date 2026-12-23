//! Compares exported blocks with the same blocks read over a node's RPC:
//!
//! export_check NODE_URL FROM TO EXPORTER [ARG...]
//!
//! Heights outside the export are left out.

use nibiru_search_backfill::Export;
use nibiru_search_feed::{Options, RpcSource, MAX_RUN};
use nibiru_search_types::BlockSource;
use std::time::Duration;

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let [url, from, to, exporter, rest @ ..] = &args[..] else {
        return Err(
            "usage: export_check NODE_URL FROM TO EXPORTER [ARG...]".into()
        );
    };
    let mut command = std::process::Command::new(exporter);
    command.args(rest);
    let mut export = Export::spawn(command)?;
    let mut node = RpcSource::connect(url, Options::default())?;
    let first = export.base().max(from.parse()?);
    let last = export.latest()?.min(to.parse()?);
    if first > last {
        return Err("the export has none of these heights".into());
    }
    // The node's RPC serves a height only when the next one exists. A node that
    // was just restarted may still be at the last height of the copy.
    let ready = node.wait(last, Duration::from_secs(60))?;
    if ready < last {
        return Err(format!("the node is at {ready}, the copy at {last}").into());
    }
    let (mut next, mut txs, mut events) = (first, 0, 0);
    while next <= last {
        let max = MAX_RUN.min((last - next + 1) as usize);
        let from_node = node.fetch(next, max)?;
        if from_node.is_empty() {
            return Err(format!("the node has no block {next}").into());
        }
        let exported = export.fetch(next, from_node.len())?;
        if exported.len() != from_node.len() {
            return Err(format!("the export is short at height {next}").into());
        }
        for (a, b) in exported.iter().zip(&from_node) {
            if a != b {
                let height = a.height;
                return Err(format!(
                    "height {height} differs\nexport: {a:?}\nnode: {b:?}"
                )
                .into());
            }
            txs += a.txs.len();
            events += a.block_events.len();
            events += a.txs.iter().map(|tx| tx.events.len()).sum::<usize>();
        }
        next += exported.len() as u64;
    }
    println!(
        "{} blocks from {first} to {last}, {txs} transactions, \
         {events} events: no difference",
        next - first
    );
    Ok(())
}
