//! Follows a node's WebSocket and compares every record with one read over
//! HTTP only. Then times a read of the same number of old blocks from each
//! HEIGHT. Usage: `follow URL BLOCKS [HEIGHT...]`.

use nibiru_search_feed::{Options, RpcSource};
use nibiru_search_types::BlockSource;
use std::time::{Duration, Instant};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let mut args = std::env::args().skip(1);
    let url = args.next().ok_or("usage: follow URL BLOCKS")?;
    let count: u64 = args.next().ok_or("usage: follow URL BLOCKS")?.parse()?;

    let mut live = RpcSource::connect(&url, Options::default())?;
    let mut http = RpcSource::connect(&url, Options::default())?;
    live.follow()?;
    let start = live.latest()? + 1;
    let (mut from, mut parent) = (start, None);
    while from < start + count {
        if live.wait(from, Duration::from_secs(30))? < from {
            return Err(format!("no block {from} after 30s").into());
        }
        for record in live.fetch(from, 16)? {
            if record.height != from
                || parent.is_some_and(|hash| hash != record.parent_hash)
            {
                return Err(format!("run broke at {from}").into());
            }
            let events: usize =
                record.txs.iter().map(|tx| tx.events.len()).sum();
            println!(
                "{} txs={} tx_events={events} block_events={}",
                record.height,
                record.txs.len(),
                record.block_events.len()
            );
            parent = Some(record.hash);
            from += 1;
            // The HTTP reader may reach a node that is a block behind.
            if http.wait(record.height, Duration::from_secs(30))? < record.height
            {
                return Err(format!(
                    "{} never appeared over HTTP",
                    record.height
                )
                .into());
            }
            let other = http.fetch(record.height, 1)?;
            if other.first() != Some(&record) {
                return Err(format!(
                    "differs over HTTP:\n{record:?}\n{other:?}"
                )
                .into());
            }
        }
    }
    println!("{:?}", live.live_status());

    for height in args {
        let first: u64 = height.parse()?;
        let (begin, mut next) = (Instant::now(), first);
        while next < first + count {
            let run = http.fetch(next, (first + count - next) as usize)?;
            if run.is_empty() {
                return Err(format!("{next} is above the tip").into());
            }
            next += run.len() as u64;
        }
        let rate = count as f64 / begin.elapsed().as_secs_f64();
        println!(
            "history from {first}: {count} blocks linked, {rate:.1} blocks/s"
        );
    }
    Ok(())
}
