//! Encoding of blocks and transactions.
//!
//! A row starts with a version byte. Version 1 is plain. Version 2 is a zstd
//! frame that holds a version 1 row, see `pack`. Decoders take both, so a
//! writer in another language can skip compression.
//!
//! Version 1 fields, in order, with nothing between them:
//!
//! ```text
//! head   = hash[32] parent_hash[32] height:uint time_unix_nanos:int
//!          chain_id:string tx_count:uint events
//! tx     = hash[32] index:uint code:uint gas_wanted:int gas_used:int
//!          bytes:bytes data:bytes codespace:string log:string info:string
//!          events
//! events = count:uint { kind:string (attributes * 2 + all_indexed):uint
//!          { key:string value:string [indexed:byte unless all_indexed] } }
//! block  = head:bytes { tx:bytes }       each one a complete row
//!
//! uint   = LEB128        int = zigzag uint        bytes = length:uint data
//! string = (length * 2):uint data, or (n * 2 + 1):uint for the nth string of
//!          at most 128 bytes written out in this row, counting from 0
//! ```

use nibiru_search_types::{Attribute, BlockRecord, Event, TxRecord};

use crate::pack::{pack, unpack};
use crate::wire::{DecodeError, Reader, Result, Writer};

const VERSION: u8 = 1;

/// A block without its transactions.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct BlockHead {
    pub chain_id: String,
    pub height: u64,
    pub time_unix_nanos: i64,
    pub hash: [u8; 32],
    pub parent_hash: [u8; 32],
    pub tx_count: u32,
    pub block_events: Vec<Event>,
}

impl BlockHead {
    /// Joins the head with its transactions, in order.
    pub fn into_block(self, txs: Vec<TxRecord>) -> BlockRecord {
        BlockRecord {
            chain_id: self.chain_id,
            height: self.height,
            time_unix_nanos: self.time_unix_nanos,
            hash: self.hash,
            parent_hash: self.parent_hash,
            txs,
            block_events: self.block_events,
        }
    }
}

/// Encodes everything in the block except the transactions, whose number is
/// kept.
pub fn encode_head(block: &BlockRecord) -> Vec<u8> {
    pack(plain_head(block))
}

fn plain_head(block: &BlockRecord) -> Vec<u8> {
    let mut w = Writer::new(VERSION);
    w.out.extend_from_slice(&block.hash);
    w.out.extend_from_slice(&block.parent_hash);
    w.uint(block.height);
    w.int(block.time_unix_nanos);
    w.string(&block.chain_id);
    w.uint(block.txs.len() as u64);
    write_events(&mut w, &block.block_events);
    w.out
}

pub fn decode_head(bytes: &[u8]) -> Result<BlockHead> {
    let bytes = unpack(bytes)?;
    let mut r = Reader::new(&bytes, VERSION)?;
    let head = BlockHead {
        hash: r.array()?,
        parent_hash: r.array()?,
        height: r.uint()?,
        time_unix_nanos: r.int()?,
        chain_id: r.string()?,
        tx_count: r.u32()?,
        block_events: read_events(&mut r)?,
    };
    r.finish()?;
    Ok(head)
}

pub fn encode_tx(tx: &TxRecord) -> Vec<u8> {
    pack(plain_tx(tx))
}

fn plain_tx(tx: &TxRecord) -> Vec<u8> {
    let mut w = Writer::new(VERSION);
    w.out.extend_from_slice(&tx.hash);
    w.uint(tx.index.into());
    w.uint(tx.code.into());
    w.int(tx.gas_wanted);
    w.int(tx.gas_used);
    w.bytes(&tx.bytes);
    w.bytes(&tx.data);
    w.string(&tx.codespace);
    w.string(&tx.log);
    w.string(&tx.info);
    write_events(&mut w, &tx.events);
    w.out
}

pub fn decode_tx(bytes: &[u8]) -> Result<TxRecord> {
    let bytes = unpack(bytes)?;
    let mut r = Reader::new(&bytes, VERSION)?;
    let tx = TxRecord {
        hash: r.array()?,
        index: r.u32()?,
        code: r.u32()?,
        gas_wanted: r.int()?,
        gas_used: r.int()?,
        bytes: r.bytes()?.to_vec(),
        data: r.bytes()?.to_vec(),
        codespace: r.string()?,
        log: r.string()?,
        info: r.string()?,
        events: read_events(&mut r)?,
    };
    r.finish()?;
    Ok(tx)
}

/// The head and each transaction, all with a length in front.
pub fn encode_block(block: &BlockRecord) -> Vec<u8> {
    let mut w = Writer::new(VERSION);
    w.bytes(&encode_head(block));
    for tx in &block.txs {
        w.bytes(&encode_tx(tx));
    }
    w.out
}

pub fn decode_block(bytes: &[u8]) -> Result<BlockRecord> {
    let mut r = Reader::new(bytes, VERSION)?;
    let head = decode_head(r.bytes()?)?;
    let mut txs = Vec::new();
    for _ in 0..head.tx_count {
        txs.push(decode_tx(r.bytes()?)?);
    }
    r.finish()?;
    Ok(head.into_block(txs))
}

/// The attribute count carries one extra bit: set when every attribute is
/// indexed, which is the usual case. Otherwise each attribute has a flag byte.
fn write_events<'a>(w: &mut Writer<'a>, events: &'a [Event]) {
    w.uint(events.len() as u64);
    for event in events {
        w.string(&event.kind);
        let all = event.attributes.iter().all(|a| a.index);
        w.uint((event.attributes.len() as u64) << 1 | u64::from(all));
        for a in &event.attributes {
            w.string(&a.key);
            w.string(&a.value);
            if !all {
                w.out.push(a.index.into());
            }
        }
    }
}

// Counts are untrusted, so the vectors grow as elements are read.
fn read_events(r: &mut Reader) -> Result<Vec<Event>> {
    let mut events = Vec::new();
    for _ in 0..r.uint()? {
        let kind = r.string()?;
        let head = r.uint()?;
        let mut attributes = Vec::new();
        for _ in 0..head >> 1 {
            let (key, value) = (r.string()?, r.string()?);
            let index = head & 1 == 1
                || match r.byte()? {
                    0 => false,
                    1 => true,
                    _ => return Err(DecodeError::Integer),
                };
            attributes.push(Attribute { key, value, index });
        }
        events.push(Event { kind, attributes });
    }
    Ok(events)
}

#[cfg(test)]
#[path = "record_test.rs"]
mod tests;
