//! Prints the wall-clock time at which each block arrives over the socket, in
//! Unix nanoseconds. Usage: `stream SOCKET CHAIN_ID FROM BLOCKS`.

use nibiru_search_feed::StreamSource;
use nibiru_search_types::BlockSource;
use std::time::{Duration, SystemTime};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let [socket, chain_id, from, blocks] = &args[..] else {
        return Err("usage: stream SOCKET CHAIN_ID FROM BLOCKS".into());
    };
    let mut source = StreamSource::new(socket, chain_id, Duration::from_secs(1));
    let mut next: u64 = from.parse()?;
    let end = next + blocks.parse::<u64>()?;
    while next < end {
        for block in source.fetch(next, (end - next) as usize)? {
            let now = SystemTime::UNIX_EPOCH.elapsed()?.as_nanos();
            println!("{} {now} {}", block.height, block.txs.len());
            next = block.height + 1;
        }
    }
    Ok(())
}
