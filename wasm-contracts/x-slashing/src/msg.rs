use nibiru_std::cw::{Binary, Decimal, HexBinary, Int128, Int64};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};

use crate::error::ContractError;

#[cw_serde]
pub struct Params {
    pub signed_blocks_window: Int64,
    pub min_signed_per_window: Decimal,
    pub downtime_jail_duration_ns: Int64,
    pub slash_fraction_double_sign: Decimal,
    pub slash_fraction_downtime: Decimal,
}

impl Params {
    pub fn validate(&self) -> Result<(), ContractError> {
        let one = Decimal::one();
        let reason = if self.signed_blocks_window.i64() <= 0 {
            "signed blocks window must be positive"
        } else if self.min_signed_per_window > one {
            "min signed per window too large"
        } else if self.downtime_jail_duration_ns.i64() <= 0 {
            "downtime jail duration must be positive"
        } else if self.slash_fraction_double_sign > one {
            "double sign slash fraction too large"
        } else if self.slash_fraction_downtime > one {
            "downtime slash fraction too large"
        } else {
            return Ok(());
        };
        Err(ContractError::InvalidParams(reason))
    }

    /// Most blocks a validator can miss in a window without a penalty.
    /// The signed minimum rounds ties to even, like the SDK decimal.
    pub fn max_missed(&self) -> i64 {
        const ONE: u128 = 1_000_000_000_000_000_000;
        let window = self.signed_blocks_window.i64();
        // At most 1e18 * 2^63, which fits u128.
        let scaled =
            self.min_signed_per_window.atomics().u128() * window as u128;
        let (whole, rest) = (scaled / ONE, scaled % ONE);
        let up = rest > ONE / 2 || (rest == ONE / 2 && whole % 2 == 1);
        window - (whole + u128::from(up)) as i64
    }
}

/// Signing state of one validator. Times are signed Unix nanoseconds.
#[cw_serde]
pub struct SigningInfo {
    pub start_height: Int64,
    /// Blocks counted since the last downtime reset.
    pub index_offset: Int64,
    pub jailed_until_ns: Int128,
    pub tombstoned: bool,
    pub missed_blocks_counter: Int64,
}

#[cw_serde]
pub struct GenesisSigningInfo {
    pub consensus_address: Binary,
    pub info: SigningInfo,
    /// Window slots holding a miss. Their count must match the counter.
    pub missed_slots: Vec<Int64>,
}

#[cw_serde]
pub struct Equivocation {
    pub consensus_address: Binary,
    pub height: Int64,
    pub time_ns: Int128,
    pub power: Int64,
}

#[cw_serde]
pub struct InstantiateMsg {
    /// Account allowed to change the params: the x/gov module address.
    pub authority: String,
    pub params: Params,
    pub signing_infos: Vec<GenesisSigningInfo>,
    pub evidence: Vec<Equivocation>,
}

#[cw_serde]
pub struct Vote {
    pub address: Binary,
    pub power: Int64,
    /// True for a commit or nil vote, false for an absent one.
    pub signed: bool,
}

/// Consensus limits. Evidence past both of them is ignored.
#[cw_serde]
pub struct EvidenceMaxAge {
    pub blocks: Int64,
    pub duration_ns: Int64,
}

#[cw_serde]
pub enum SudoMsg {
    /// Must run exactly once at every height. The host must fail the block
    /// if it returns an error.
    BeginBlock {
        votes: Vec<Vote>,
        /// Duplicate votes and light client attacks.
        evidence: Vec<Equivocation>,
        evidence_max_age: Option<EvidenceMaxAge>,
    },
    /// An effect of x/staking that the host passes on.
    Hook(Hook),
    /// Writes the live offset and missed count of every running validator
    /// into its signing info and stops counting them, so the stored records
    /// equal the native genesis. The host sends it once to a contract
    /// restored from genesis, at the height after the export.
    Settle {},
}

/// The x/staking hook this contract needs, in x-staking's format. The host
/// must not send the others.
#[cw_serde]
pub enum Hook {
    AfterValidatorBonded {
        validator: String,
        /// Bech32 consensus address.
        cons_addr: String,
    },
}

#[cw_serde]
pub enum ExecuteMsg {
    /// Releases the validator operated by the sender.
    Unjail {},
    /// Replaces all params. Only the authority can call this.
    UpdateParams { params: Params },
}

#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(Params)]
    Params {},
    /// `address` is the bech32 consensus address.
    #[returns(SigningInfoResponse)]
    SigningInfo { address: String },
    /// Ordered by address bytes.
    #[returns(Vec<SigningInfoResponse>)]
    SigningInfos {
        start_after: Option<String>,
        limit: Option<u32>,
    },
    /// Every window slot that holds a miss, in ascending order.
    #[returns(Vec<Int64>)]
    MissedSlots { address: String },
    #[returns(Option<Equivocation>)]
    Evidence { hash: HexBinary },
    /// Ordered by evidence hash.
    #[returns(Vec<EvidenceResponse>)]
    AllEvidence {
        start_after: Option<HexBinary>,
        limit: Option<u32>,
    },
}

#[cw_serde]
pub struct SigningInfoResponse {
    pub address: String,
    pub info: SigningInfo,
}

#[cw_serde]
pub struct EvidenceResponse {
    pub hash: HexBinary,
    pub evidence: Equivocation,
}
