//! Storage layout.
//!
//! | Key | Value |
//! |---|---|
//! | `params`, `authority` | JSON |
//! | `info` / address | JSON [`SigningInfo`] |
//! | `running` | 28 bytes per validator: address, base height |
//! | `misses` | 8 bytes per validator: missed count, in `running` order |
//! | `chunks` / address / u32 | 256 slots, bit `i % 8` of byte `i / 8` |
//! | `evidence` / hash | JSON [`Equivocation`] |
//! | `pending` | JSON, only between a slash and its reply |
//!
//! Integers are big endian. A validator is in `running` while its votes are
//! being counted. Its offset is then `height - base`, so counting a signed
//! block writes nothing. The offset and count in `info` are current only
//! while the validator is outside `running`. An import can leave `running`
//! and `misses` empty: the first block fills them from `info`.

use nibiru_std::cw::{Binary, Order, StdError, StdResult, Storage};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::{Item, Map};

use crate::msg::{Equivocation, EvidenceMaxAge, Params, SigningInfo, Vote};

pub const PARAMS: Item<Params> = Item::new("params");
pub const AUTHORITY: Item<String> = Item::new("authority");
pub const INFO: Map<&[u8], SigningInfo> = Map::new("info");
pub const EVIDENCE: Map<&[u8], Equivocation> = Map::new("evidence");
pub const PENDING: Item<Pending> = Item::new("pending");

const RUNNING: &[u8] = b"running";
const MISSES: &[u8] = b"misses";
/// Values are raw bytes. The map type only builds the keys.
const CHUNKS: Map<(&[u8], u32), Binary> = Map::new("chunks");

pub const ADDRESS_LEN: usize = 20;
pub type ConsAddress = [u8; ADDRESS_LEN];

const CHUNK_BYTES: usize = 32;
const CHUNK_SLOTS: i64 = CHUNK_BYTES as i64 * 8;

/// The rest of a block, saved while x/staking applies a slash.
#[cw_serde]
pub struct Pending {
    pub slashed: Slashed,
    pub rest: Work,
}

#[cw_serde]
pub struct Slashed {
    pub address: Binary,
    pub power: nibiru_std::cw::Int64,
    pub double_sign: bool,
    pub jail: bool,
}

#[cw_serde]
pub struct Work {
    pub votes: Vec<Vote>,
    pub evidence: Vec<Equivocation>,
    pub evidence_max_age: Option<EvidenceMaxAge>,
}

#[derive(Clone, Debug, PartialEq)]
pub struct Counted {
    pub address: ConsAddress,
    pub base: i64,
    pub missed: i64,
}

/// Validators whose votes are being counted, sorted by address.
pub struct Running {
    pub list: Vec<Counted>,
    members_changed: bool,
    misses_changed: bool,
}

impl Running {
    pub fn load(storage: &dyn Storage) -> StdResult<Self> {
        let members = storage.get(RUNNING).unwrap_or_default();
        let misses = storage.get(MISSES).unwrap_or_default();
        let entry = ADDRESS_LEN + 8;
        if members.len() % entry != 0
            || misses.len() % 8 != 0
            || members.len() / entry != misses.len() / 8
        {
            return Err(StdError::generic_err("corrupt running validators"));
        }
        let list = members
            .chunks_exact(entry)
            .zip(misses.chunks_exact(8))
            .map(|(member, missed)| {
                let (address, base) = member.split_at(ADDRESS_LEN);
                Counted {
                    address: address.try_into().expect("20 bytes"),
                    base: i64::from_be_bytes(base.try_into().expect("8 bytes")),
                    missed: i64::from_be_bytes(
                        missed.try_into().expect("8 bytes"),
                    ),
                }
            })
            .collect();
        Ok(Self {
            list,
            members_changed: false,
            misses_changed: false,
        })
    }

    pub fn save(&self, storage: &mut dyn Storage) {
        if self.members_changed {
            let mut members = Vec::with_capacity(self.list.len() * 28);
            for v in &self.list {
                members.extend_from_slice(&v.address);
                members.extend_from_slice(&v.base.to_be_bytes());
            }
            set_or_remove(storage, RUNNING, &members, self.list.is_empty());
        }
        if self.members_changed || self.misses_changed {
            let misses: Vec<u8> = self
                .list
                .iter()
                .flat_map(|v| v.missed.to_be_bytes())
                .collect();
            set_or_remove(storage, MISSES, &misses, self.list.is_empty());
        }
    }

    pub fn find(&self, address: &ConsAddress) -> Result<usize, usize> {
        self.list.binary_search_by(|v| v.address.cmp(address))
    }

    pub fn insert(&mut self, position: usize, validator: Counted) {
        self.list.insert(position, validator);
        self.members_changed = true;
    }

    pub fn remove(&mut self, position: usize) -> Counted {
        self.members_changed = true;
        self.list.remove(position)
    }

    pub fn add_misses(&mut self, position: usize, change: i64) {
        self.list[position].missed += change;
        self.misses_changed = true;
    }
}

fn set_or_remove(
    storage: &mut dyn Storage,
    key: &[u8],
    value: &[u8],
    remove: bool,
) {
    if remove {
        storage.remove(key);
    } else {
        storage.set(key, value);
    }
}

fn locate(slot: i64) -> (u32, usize, u8) {
    let bit = (slot % CHUNK_SLOTS) as usize;
    ((slot / CHUNK_SLOTS) as u32, bit / 8, 1 << (bit % 8))
}

pub fn slot_missed(
    storage: &dyn Storage,
    address: &ConsAddress,
    slot: i64,
) -> bool {
    let (chunk, byte, mask) = locate(slot);
    storage
        .get(&CHUNKS.key((address, chunk)))
        .is_some_and(|bits| bits[byte] & mask != 0)
}

/// Flips one slot. A chunk without misses is deleted.
pub fn flip_slot(storage: &mut dyn Storage, address: &ConsAddress, slot: i64) {
    let (chunk, byte, mask) = locate(slot);
    let key = CHUNKS.key((address, chunk));
    let mut bits = storage.get(&key).unwrap_or_else(|| vec![0; CHUNK_BYTES]);
    bits[byte] ^= mask;
    let empty = bits.iter().all(|b| *b == 0);
    set_or_remove(storage, &key, &bits, empty);
}

fn chunk_indexes(
    storage: &dyn Storage,
    address: &ConsAddress,
) -> StdResult<Vec<u32>> {
    CHUNKS
        .prefix(address)
        .keys(storage, None, None, Order::Ascending)
        .collect()
}

pub fn clear_slots(
    storage: &mut dyn Storage,
    address: &ConsAddress,
) -> StdResult<()> {
    for chunk in chunk_indexes(storage, address)? {
        storage.remove(&CHUNKS.key((address, chunk)));
    }
    Ok(())
}

pub fn missed_slots(
    storage: &dyn Storage,
    address: &ConsAddress,
) -> StdResult<Vec<i64>> {
    let mut slots = vec![];
    for chunk in chunk_indexes(storage, address)? {
        let bits = storage
            .get(&CHUNKS.key((address, chunk)))
            .unwrap_or_default();
        for bit in 0..bits.len() * 8 {
            if bits[bit / 8] & (1 << (bit % 8)) != 0 {
                slots.push(i64::from(chunk) * CHUNK_SLOTS + bit as i64);
            }
        }
    }
    Ok(slots)
}
