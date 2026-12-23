//! Commits blocks sent on stdin and reports how long each took. Driven by
//! contrib/bench/commit-sync/run.py, which describes the format.
//!
//!     commit_worker FILE sync|background STORE...

use std::io::{self, BufReader, Read, Write};
use std::thread::sleep;
use std::time::{Duration, Instant};

use nibiru_node_store::{store_key, FlatStore};
use nibiru_node_types::{Batch, StateStore};

fn main() -> io::Result<()> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let [file, mode, stores @ ..] = &args[..] else {
        panic!("usage: commit_worker FILE sync|background STORE...");
    };
    let names: Vec<&str> = stores.iter().map(String::as_str).collect();
    let mut store = FlatStore::open(file, &names).unwrap();
    if mode == "background" {
        store = store.with_background_sync();
    }
    let mut input = BufReader::new(io::stdin().lock());
    while let Some((wait, block)) = read_block(&mut input, stores)? {
        let height = store.height() + 1;
        let start = Instant::now();
        let hash = store.commit(height, block).unwrap();
        let commit = start.elapsed();
        // Watch the sync only when asked. Without a pause the next commit waits
        // for it, and that wait belongs to the measurement.
        while wait && store.synced_height() < height {
            sleep(Duration::from_micros(100));
        }
        let durable = start.elapsed();
        let hash: String = hash.iter().map(|b| format!("{b:02x}")).collect();
        println!("{} {} {hash}", commit.as_nanos(), durable.as_nanos());
        io::stdout().flush()?;
    }
    store.sync().unwrap();
    Ok(())
}

/// The next block, and whether to wait until it is on disk.
fn read_block(
    input: &mut impl Read,
    stores: &[String],
) -> io::Result<Option<(bool, Batch)>> {
    let mut wait = [0];
    if input.read(&mut wait)? == 0 {
        return Ok(None);
    }
    let mut number = || -> io::Result<u32> {
        let mut bytes = [0; 4];
        input.read_exact(&mut bytes)?;
        Ok(u32::from_be_bytes(bytes))
    };
    let (count, size) = (number()?, number()?);
    let mut bytes = vec![0; size as usize];
    input.read_exact(&mut bytes)?;
    let mut rest = &bytes[..];
    let mut take = |n: usize| {
        let (head, tail) = rest.split_at(n);
        rest = tail;
        head
    };
    let mut block = Batch::new();
    for _ in 0..count {
        let head = take(4);
        let store = &stores[head[0] as usize];
        let (key, value) =
            (head[1] as usize, u16::from_be_bytes([head[2], head[3]]));
        let key = store_key(store, take(key));
        block.insert(key, Some(take(value as usize).to_vec()));
    }
    Ok(Some((wait[0] == 1, block)))
}
