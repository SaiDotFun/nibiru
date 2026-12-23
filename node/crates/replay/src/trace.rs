use std::collections::BTreeMap;
use std::fs::File;
use std::io::{BufReader, Read};
use std::path::PathBuf;

use anyhow::{bail, ensure, Context, Result};
use nibiru_node_abci::abci::{
    RequestFinalizeBlock, RequestInitChain, ResponseFinalizeBlock, ResponseInitChain,
};
use nibiru_node_store::store_key;
use prost::Message;

/// Records by state key (`nibiru_node_store::store_key`).
pub type Records = BTreeMap<Vec<u8>, Vec<u8>>;

/// One changed record. `None` deletes it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Write {
    pub state_key: Vec<u8>,
    pub value: Option<Vec<u8>>,
}

/// Net writes by phase number, as in `FORMAT.md`.
pub type Phases = BTreeMap<u32, Vec<Write>>;

#[derive(Clone, Debug)]
pub struct Genesis {
    pub request: RequestInitChain,
    pub writes: Phases,
    pub response: ResponseInitChain,
}

#[derive(Clone, Debug)]
pub struct Block {
    pub request: RequestFinalizeBlock,
    pub writes: Phases,
    pub response: ResponseFinalizeBlock,
}

/// An open trace directory. It is read as a stream, one block at a time.
pub struct Trace {
    /// Every persistent store of the Go node.
    pub stores: Vec<String>,
    pub start: Start,
    dir: PathBuf,
    input: BufReader<File>,
    /// The last block read, or the height that the trace starts from.
    height: u64,
}

pub enum Start {
    Genesis(Box<Genesis>),
    /// The committed records at a height.
    State(u64, Records),
}

impl Trace {
    pub fn open(dir: impl Into<PathBuf>) -> Result<Self> {
        let dir = dir.into();
        let path = dir.join("trace.bin");
        let file = File::open(&path).with_context(|| format!("open {}", path.display()))?;
        let mut input = BufReader::new(file);
        let (kind, names) = read_frame(&mut input)?;
        ensure!(kind == b'S', "the trace does not begin with its store names");
        let stores = String::from_utf8(names)?.lines().map(String::from).collect();

        let state = dir.join("state.jsonl");
        let (start, height) = if state.exists() {
            let mut records = Records::new();
            let file = BufReader::new(File::open(&state)?);
            let summary = cutover_reader::read_export(file, |e| {
                records.insert(store_key(e.store, e.key), e.value.to_vec());
                Ok(())
            })
            .with_context(|| format!("read {}", state.display()))?;
            (Start::State(summary.height, records), summary.height)
        } else {
            let (kind, request) = read_frame(&mut input)?;
            ensure!(kind == b'I', "a trace without state.jsonl must begin with genesis");
            let (writes, response) = read_step(&mut input, b'i')?;
            let request = RequestInitChain::decode(&request[..])?;
            let height = u64::try_from(request.initial_height)?.max(1) - 1;
            let response = ResponseInitChain::decode(&response[..])?;
            (Start::Genesis(Box::new(Genesis { request, writes, response })), height)
        };
        Ok(Self { stores, start, dir, input, height })
    }

    /// Contract code, in files named `CHECKSUM.wasm`.
    pub fn wasm_dir(&self) -> PathBuf {
        self.dir.join("wasm")
    }

    /// The next block, or `None` after the last one.
    pub fn next_block(&mut self) -> Result<Option<Block>> {
        let after = self.height;
        self.read_block().with_context(|| format!("trace after height {after}"))
    }

    fn read_block(&mut self) -> Result<Option<Block>> {
        let (kind, payload) = read_frame(&mut self.input)?;
        match kind {
            b'B' => {}
            b'.' => {
                let last = u64::from_be_bytes(payload[..].try_into()?);
                ensure!(last == self.height, "the trace should end at height {last}");
                return Ok(None);
            }
            _ => bail!("frame {:?} where a block should begin", kind as char),
        }
        let request = RequestFinalizeBlock::decode(&payload[..])?;
        ensure!(
            request.height == self.height as i64 + 1,
            "block {} does not follow",
            request.height
        );
        let (writes, response) = read_step(&mut self.input, b'R')?;
        let response = ResponseFinalizeBlock::decode(&response[..])?;
        self.height += 1;
        Ok(Some(Block { request, writes, response }))
    }
}

/// Reads writes up to and including the response frame.
fn read_step(input: &mut impl Read, end: u8) -> Result<(Phases, Vec<u8>)> {
    let mut phases = Phases::new();
    loop {
        let (kind, payload) = read_frame(input)?;
        if kind == end {
            return Ok((phases, payload));
        }
        ensure!(kind == b'W', "frame {:?} among writes", kind as char);
        let mut rest = &payload[..];
        let phase = u32::from_be_bytes(take(&mut rest, 4)?.try_into()?);
        let writes = phases.entry(phase).or_default();
        while !rest.is_empty() {
            let len = take(&mut rest, 1)?[0] as usize;
            let store = std::str::from_utf8(take(&mut rest, len)?)?;
            let state_key = store_key(store, take_bytes(&mut rest)?);
            let value = match take(&mut rest, 1)? {
                [0] => None,
                [1] => Some(take_bytes(&mut rest)?.to_vec()),
                other => bail!("write marker {other:?}"),
            };
            writes.push(Write { state_key, value });
        }
    }
}

fn take<'a>(rest: &mut &'a [u8], len: usize) -> Result<&'a [u8]> {
    ensure!(len <= rest.len(), "a write is cut off");
    let (head, tail) = rest.split_at(len);
    *rest = tail;
    Ok(head)
}

fn take_bytes<'a>(rest: &mut &'a [u8]) -> Result<&'a [u8]> {
    let len = u32::from_be_bytes(take(rest, 4)?.try_into()?);
    take(rest, len as usize)
}

fn read_frame(input: &mut impl Read) -> Result<(u8, Vec<u8>)> {
    let mut head = [0; 5];
    input.read_exact(&mut head).context("the trace is cut off")?;
    let len = u32::from_be_bytes(head[1..].try_into()?);
    let mut payload = Vec::new();
    input.take(len.into()).read_to_end(&mut payload)?;
    ensure!(payload.len() == len as usize, "the trace is cut off inside a frame");
    Ok((head[0], payload))
}
