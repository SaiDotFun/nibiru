use bytes::Bytes;
use nibiru_bft_proto::{abci, types as pb, version, Message, Timestamp};

use crate::error::{ensure, required, validate_hash, Error, Result};
use crate::{
    evidence_hash, merkle, Address, Commit, Evidence, Hash, PartSet,
    PartSetHeader, Time, MAX_SIGNATURE_SIZE,
};

pub const BLOCK_PROTOCOL: u64 = 11;
pub const MAX_CHAIN_ID_LEN: usize = 50;
/// 100 MiB, the most that consensus params can allow.
pub const MAX_BLOCK_SIZE: i64 = 104_857_600;
pub const BLOCK_PART_SIZE: u32 = 65_536;
pub const MAX_BLOCK_PARTS: u32 =
    (MAX_BLOCK_SIZE / BLOCK_PART_SIZE as i64) as u32 + 1;

/// The default value stands for nil.
#[derive(
    Clone, Debug, Default, PartialEq, Eq, PartialOrd, Ord, std::hash::Hash,
)]
pub struct BlockId {
    pub hash: Hash,
    pub parts: PartSetHeader,
}

impl BlockId {
    pub fn is_zero(&self) -> bool {
        self.hash.is_empty() && self.parts.is_zero()
    }

    pub fn is_complete(&self) -> bool {
        self.hash.len() == 32
            && self.parts.total > 0
            && self.parts.hash.len() == 32
    }

    /// Orders the two votes in duplicate vote evidence, as Go's `Key` does.
    pub fn key(&self) -> Vec<u8> {
        let mut key = self.hash.to_vec();
        key.extend(pb::PartSetHeader::from(&self.parts).encode_to_vec());
        key
    }

    pub fn validate(&self) -> Result<()> {
        validate_hash(&self.hash, "BlockID hash")?;
        validate_hash(&self.parts.hash, "PartSetHeader hash")
    }

    pub(crate) fn canonical(&self) -> Option<pb::CanonicalBlockId> {
        (!self.is_zero()).then(|| pb::CanonicalBlockId {
            hash: self.hash.clone(),
            part_set_header: Some(pb::CanonicalPartSetHeader {
                total: self.parts.total,
                hash: self.parts.hash.clone(),
            }),
        })
    }
}

impl TryFrom<Option<pb::BlockId>> for BlockId {
    type Error = Error;
    fn try_from(id: Option<pb::BlockId>) -> Result<Self> {
        let id = id.unwrap_or_default();
        let id = Self {
            hash: id.hash,
            parts: id.part_set_header.try_into()?,
        };
        id.validate()?;
        Ok(id)
    }
}

impl From<&BlockId> for pb::BlockId {
    fn from(id: &BlockId) -> Self {
        Self {
            hash: id.hash.clone(),
            part_set_header: Some((&id.parts).into()),
        }
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Version {
    pub block: u64,
    pub app: u64,
}

impl From<Option<version::Consensus>> for Version {
    fn from(v: Option<version::Consensus>) -> Self {
        let v = v.unwrap_or_default();
        Self {
            block: v.block,
            app: v.app,
        }
    }
}

impl From<Version> for version::Consensus {
    fn from(v: Version) -> Self {
        Self {
            block: v.block,
            app: v.app,
        }
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Header {
    pub version: Version,
    /// Any bytes are allowed, and they are part of the hash.
    pub chain_id: Bytes,
    pub height: i64,
    pub time: Time,
    pub last_block_id: BlockId,
    pub last_commit_hash: Hash,
    pub data_hash: Hash,
    pub validators_hash: Hash,
    pub next_validators_hash: Hash,
    pub consensus_hash: Hash,
    /// State after the previous block. The application chooses its length.
    pub app_hash: Hash,
    pub last_results_hash: Hash,
    pub evidence_hash: Hash,
    pub proposer_address: Address,
}

impl Header {
    /// The block hash. Empty without a validators hash, as in Go.
    pub fn hash(&self) -> Hash {
        if self.validators_hash.is_empty() {
            return Hash::new();
        }
        let root = merkle::root(&[
            version::Consensus::from(self.version).encode_to_vec(),
            // Encoded as google.protobuf wrapper messages.
            self.chain_id.encode_to_vec(),
            self.height.encode_to_vec(),
            Timestamp::from(self.time).encode_to_vec(),
            pb::BlockId::from(&self.last_block_id).encode_to_vec(),
            self.last_commit_hash.encode_to_vec(),
            self.data_hash.encode_to_vec(),
            self.validators_hash.encode_to_vec(),
            self.next_validators_hash.encode_to_vec(),
            self.consensus_hash.encode_to_vec(),
            self.app_hash.encode_to_vec(),
            self.last_results_hash.encode_to_vec(),
            self.evidence_hash.encode_to_vec(),
            self.proposer_address.encode_to_vec(),
        ]);
        Bytes::copy_from_slice(&root)
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(
            self.version.block == BLOCK_PROTOCOL,
            "block protocol is {}",
            self.version.block
        );
        ensure!(
            self.chain_id.len() <= MAX_CHAIN_ID_LEN,
            "chain ID is too long"
        );
        ensure!(
            self.height > 0,
            "header height {} is not positive",
            self.height
        );
        self.last_block_id
            .validate()
            .map_err(|e| e.within("LastBlockID"))?;
        for (hash, name) in [
            (&self.last_commit_hash, "LastCommitHash"),
            (&self.data_hash, "DataHash"),
            (&self.evidence_hash, "EvidenceHash"),
            (&self.validators_hash, "ValidatorsHash"),
            (&self.next_validators_hash, "NextValidatorsHash"),
            (&self.consensus_hash, "ConsensusHash"),
            (&self.last_results_hash, "LastResultsHash"),
        ] {
            validate_hash(hash, name)?;
        }
        ensure!(
            self.proposer_address.len() == 20,
            "proposer address has {} bytes",
            self.proposer_address.len()
        );
        Ok(())
    }
}

impl TryFrom<pb::Header> for Header {
    type Error = Error;
    fn try_from(h: pb::Header) -> Result<Self> {
        let header = Self {
            version: h.version.into(),
            chain_id: h.chain_id,
            height: h.height,
            time: h.time.try_into()?,
            last_block_id: h.last_block_id.try_into()?,
            last_commit_hash: h.last_commit_hash,
            data_hash: h.data_hash,
            validators_hash: h.validators_hash,
            next_validators_hash: h.next_validators_hash,
            consensus_hash: h.consensus_hash,
            app_hash: h.app_hash,
            last_results_hash: h.last_results_hash,
            evidence_hash: h.evidence_hash,
            proposer_address: h.proposer_address,
        };
        header.validate()?;
        Ok(header)
    }
}

impl From<&Header> for pb::Header {
    fn from(h: &Header) -> Self {
        Self {
            version: Some(h.version.into()),
            chain_id: h.chain_id.clone(),
            height: h.height,
            time: Some(h.time.into()),
            last_block_id: Some((&h.last_block_id).into()),
            last_commit_hash: h.last_commit_hash.clone(),
            data_hash: h.data_hash.clone(),
            validators_hash: h.validators_hash.clone(),
            next_validators_hash: h.next_validators_hash.clone(),
            consensus_hash: h.consensus_hash.clone(),
            app_hash: h.app_hash.clone(),
            last_results_hash: h.last_results_hash.clone(),
            evidence_hash: h.evidence_hash.clone(),
            proposer_address: h.proposer_address.clone(),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Block {
    pub header: Header,
    pub txs: Vec<Bytes>,
    pub evidence: Vec<Evidence>,
    /// Empty in the first block.
    pub last_commit: Commit,
}

impl Block {
    /// A block whose header has only the version, the height and the hashes of
    /// its contents. `State::make_block` fills in the rest.
    pub fn new(
        height: i64,
        txs: Vec<Bytes>,
        last_commit: Commit,
        evidence: Vec<Evidence>,
    ) -> Self {
        let header = Header {
            version: Version {
                block: BLOCK_PROTOCOL,
                app: 0,
            },
            height,
            last_commit_hash: last_commit.hash(),
            data_hash: txs_hash(&txs),
            evidence_hash: evidence_hash(&evidence),
            ..Default::default()
        };
        Self {
            header,
            txs,
            evidence,
            last_commit,
        }
    }

    pub fn hash(&self) -> Hash {
        self.header.hash()
    }

    pub fn encode(&self) -> Bytes {
        pb::Block::from(self).encode_to_vec().into()
    }

    /// Decodes and validates an assembled part set.
    pub fn decode(data: Bytes) -> Result<Self> {
        nibiru_bft_proto::decode::<pb::Block>(data)
            .map_err(|e| Error::Invalid(e.to_string()))?
            .try_into()
    }

    /// The parts in which consensus gossips this block.
    pub fn part_set(&self) -> PartSet {
        PartSet::from_data(self.encode(), BLOCK_PART_SIZE)
    }

    /// Checks everything that needs no state.
    pub fn validate(&self) -> Result<()> {
        self.header.validate()?;
        self.last_commit
            .validate()
            .map_err(|e| e.within("LastCommit"))?;
        let header = &self.header;
        ensure!(
            header.last_commit_hash == self.last_commit.hash(),
            "wrong LastCommitHash"
        );
        ensure!(header.data_hash == txs_hash(&self.txs), "wrong DataHash");
        for (i, ev) in self.evidence.iter().enumerate() {
            ev.validate()
                .map_err(|e| e.within(format!("evidence {i}")))?;
        }
        ensure!(
            header.evidence_hash == evidence_hash(&self.evidence),
            "wrong EvidenceHash"
        );
        Ok(())
    }
}

impl TryFrom<pb::Block> for Block {
    type Error = Error;
    fn try_from(b: pb::Block) -> Result<Self> {
        let block = Self {
            header: b.header.unwrap_or_default().try_into()?,
            txs: b.data.unwrap_or_default().txs,
            evidence: b
                .evidence
                .unwrap_or_default()
                .evidence
                .into_iter()
                .map(TryInto::try_into)
                .collect::<Result<_>>()?,
            last_commit: required(b.last_commit, "LastCommit")?.try_into()?,
        };
        block.validate()?;
        Ok(block)
    }
}

impl From<&Block> for pb::Block {
    fn from(b: &Block) -> Self {
        Self {
            header: Some((&b.header).into()),
            data: Some(pb::Data { txs: b.txs.clone() }),
            evidence: Some(pb::EvidenceList {
                evidence: b.evidence.iter().map(Into::into).collect(),
            }),
            last_commit: Some((&b.last_commit).into()),
        }
    }
}

/// The Merkle root of the transaction hashes.
pub fn txs_hash(txs: &[Bytes]) -> Hash {
    let leaves: Vec<_> = txs.iter().map(|tx| merkle::sha256(tx)).collect();
    Bytes::copy_from_slice(&merkle::root(&leaves))
}

/// `LastResultsHash` of the next block: the results without logs, events and
/// other fields that may differ between nodes.
pub fn results_hash(results: &[abci::ExecTxResult]) -> Hash {
    let leaves: Vec<_> = results
        .iter()
        .map(|r| {
            abci::ExecTxResult {
                code: r.code,
                data: r.data.clone(),
                gas_wanted: r.gas_wanted,
                gas_used: r.gas_used,
                ..Default::default()
            }
            .encode_to_vec()
        })
        .collect();
    Bytes::copy_from_slice(&merkle::root(&leaves))
}

/// Room for transactions in a block of `max_bytes`, after the header, the
/// evidence and one signature from each validator.
pub fn max_data_bytes(
    max_bytes: i64,
    evidence_bytes: i64,
    validators: usize,
) -> Result<i64> {
    const BLOCK_OVERHEAD: i64 = 11;
    const HEADER: i64 = 626;
    const COMMIT_OVERHEAD: i64 = 94;
    // Signature, address, flag, timestamp, and protobuf framing.
    const COMMIT_SIG: i64 = MAX_SIGNATURE_SIZE as i64 + 20 + 1 + 14 + 11 + 3;
    let commit = COMMIT_OVERHEAD + COMMIT_SIG * validators as i64;
    let room = max_bytes - BLOCK_OVERHEAD - HEADER - commit - evidence_bytes;
    ensure!(
        room >= 0,
        "a block of {max_bytes} bytes has no room for transactions"
    );
    Ok(room)
}

/// What the block store keeps beside each block.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct BlockMeta {
    pub block_id: BlockId,
    pub block_size: i64,
    pub header: Header,
    pub num_txs: i64,
}

impl BlockMeta {
    pub fn new(block: &Block, parts: &PartSet) -> Self {
        Self {
            block_id: BlockId {
                hash: block.hash(),
                parts: parts.header().clone(),
            },
            block_size: parts.byte_size() as i64,
            header: block.header.clone(),
            num_txs: block.txs.len() as i64,
        }
    }
}

impl TryFrom<pb::BlockMeta> for BlockMeta {
    type Error = Error;
    fn try_from(m: pb::BlockMeta) -> Result<Self> {
        let meta = Self {
            block_id: m.block_id.try_into()?,
            block_size: m.block_size,
            header: m.header.unwrap_or_default().try_into()?,
            num_txs: m.num_txs,
        };
        ensure!(
            meta.block_id.hash == meta.header.hash(),
            "block ID is not the header's hash"
        );
        Ok(meta)
    }
}

impl From<&BlockMeta> for pb::BlockMeta {
    fn from(m: &BlockMeta) -> Self {
        Self {
            block_id: Some((&m.block_id).into()),
            block_size: m.block_size,
            header: Some((&m.header).into()),
            num_txs: m.num_txs,
        }
    }
}
