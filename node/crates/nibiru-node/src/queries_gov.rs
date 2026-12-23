//! Gov proposals from the records of the x-gov contract, as in x/gov/query.go.

use nibiru_node_fees::sdk;
use nibiru_node_types::KvRead;
use nibiru_node_wasm_host as wasm;
use nibiru_std::proto::cosmos::base::v1beta1::Coin;
use nibiru_std::proto::cosmos::gov::v1::{
    DepositParams, MsgSubmitProposal, Params, Proposal, QueryParamsRequest,
    QueryParamsResponse, QueryProposalRequest, QueryProposalResponse,
    QueryProposalsResponse, QueryVoteRequest, QueryVoteResponse, TallyParams,
    TallyResult, Vote, VotingParams, WeightedVoteOption,
};
use prost::Message;
use prost_types::Timestamp;
use serde::{Deserialize, Deserializer};

use crate::contract_query_modules::{nanos, parse, plain};
use crate::queries::{
    address as parse_address, contract_store, from_json, from_proto, from_text,
    paginate, request, status, PageRequest,
};
use crate::{Error, Result};

/// The contract's names, at their protobuf numbers.
const STATUSES: [&str; 6] = [
    "",
    "deposit_period",
    "voting_period",
    "passed",
    "rejected",
    "failed",
];

#[derive(Clone, PartialEq, prost::Message)]
struct ProposalsRequest {
    #[prost(int32, tag = "1")]
    proposal_status: i32,
    #[prost(string, tag = "2")]
    voter: String,
    #[prost(string, tag = "3")]
    depositor: String,
    #[prost(message, optional, tag = "4")]
    pagination: Option<PageRequest>,
}

#[derive(Deserialize)]
struct ProposalRecord {
    id: u64,
    status: String,
    final_tally_result: Tally,
    #[serde(deserialize_with = "from_text")]
    submit_time: i64,
    #[serde(deserialize_with = "from_text")]
    deposit_end_time: i64,
    total_deposit: Vec<CoinRecord>,
    #[serde(deserialize_with = "optional_nanos")]
    voting_start_time: Option<i64>,
    #[serde(deserialize_with = "optional_nanos")]
    voting_end_time: Option<i64>,
    metadata: String,
    title: String,
    summary: String,
    proposer: String,
}

#[derive(Deserialize)]
struct Tally {
    yes: String,
    abstain: String,
    no: String,
    no_with_veto: String,
}

#[derive(Deserialize)]
struct CoinRecord {
    denom: String,
    amount: String,
}

fn optional_nanos<'de, D: Deserializer<'de>>(
    d: D,
) -> std::result::Result<Option<i64>, D::Error> {
    let text = Option::<String>::deserialize(d)?;
    text.map(|t| t.parse().map_err(serde::de::Error::custom))
        .transpose()
}

/// The part of a map's key before its last component.
fn map_prefix(store: &[u8], name: &str, id: Option<&[u8]>) -> Vec<u8> {
    let mut out = store.to_vec();
    for part in [Some(name.as_bytes()), id].into_iter().flatten() {
        // Names and ids are a few bytes long.
        out.extend((part.len() as u16).to_be_bytes());
        out.extend(part);
    }
    out
}

pub(crate) fn proposals(view: &dyn KvRead, data: &[u8]) -> Result<Vec<u8>> {
    let request: ProposalsRequest = request(data)?;
    let Some(store) = contract_store(view, "x/gov")? else {
        return Err(sdk::unknown_request(
            "gov is not a contract at this height, and this node has no other gov",
        )
        .into());
    };
    for address in [&request.voter, &request.depositor] {
        if !address.is_empty() {
            parse_address(address, "nibi")
                .map_err(|e| status("InvalidArgument", e))?;
        }
    }
    // Go ignores a status that does not exist.
    let wanted = usize::try_from(request.proposal_status)
        .ok()
        .filter(|&s| s != 0)
        .and_then(|s| STATUSES.get(s));
    let has = |map: &str, id: &[u8], address: &str| -> Result<bool> {
        let prefix = map_prefix(&store, map, Some(id));
        Ok(address.is_empty()
            || view.get(&[&prefix, address.as_bytes()].concat())?.is_some())
    };
    let (proposals, pagination) = paginate(
        view,
        &map_prefix(&store, "proposals", None),
        request.pagination,
        |id, value| {
            let record: ProposalRecord = from_json(value)?;
            if wanted.is_some_and(|s| record.status != **s)
                || !has("votes", id, &request.voter)?
                || !has("deposits", id, &request.depositor)?
            {
                return Ok(None);
            }
            let chunks = map_prefix(&store, "messages", Some(id));
            proposal(record, messages(view, &chunks)?).map(Some)
        },
    )?;
    Ok(QueryProposalsResponse {
        proposals,
        pagination,
    }
    .encode_to_vec())
}

/// The contract cuts long messages into numbered records. Joined, they are the
/// first field of `MsgSubmitProposal`.
fn messages(view: &dyn KvRead, prefix: &[u8]) -> Result<Vec<prost_types::Any>> {
    let mut all = vec![];
    for index in 0u32.. {
        let key = [prefix, &index.to_be_bytes()].concat();
        let Some(chunk) = view.get(&key)? else { break };
        all.extend(chunk);
    }
    Ok(from_proto::<MsgSubmitProposal>(&all)?.messages)
}

fn proposal(
    record: ProposalRecord,
    messages: Vec<prost_types::Any>,
) -> Result<Proposal> {
    let status = STATUSES
        .iter()
        .position(|name| *name == record.status && !name.is_empty())
        .ok_or_else(|| {
            Error::Node(format!("unknown x-gov value {:?}", record.status))
        })?;
    let at = |nanos: i64| Timestamp {
        seconds: nanos.div_euclid(1_000_000_000),
        nanos: nanos.rem_euclid(1_000_000_000) as i32,
    };
    let tally = record.final_tally_result;
    let coin = |c: CoinRecord| Coin {
        denom: c.denom,
        amount: c.amount,
    };
    Ok(Proposal {
        id: record.id,
        messages,
        status: status as i32,
        final_tally_result: Some(TallyResult {
            yes_count: tally.yes,
            abstain_count: tally.abstain,
            no_count: tally.no,
            no_with_veto_count: tally.no_with_veto,
        }),
        submit_time: Some(at(record.submit_time)),
        deposit_end_time: Some(at(record.deposit_end_time)),
        total_deposit: record.total_deposit.into_iter().map(coin).collect(),
        voting_start_time: record.voting_start_time.map(at),
        voting_end_time: record.voting_end_time.map(at),
        metadata: record.metadata,
        title: record.title,
        summary: record.summary,
        proposer: record.proposer,
    })
}

/// The contract's names, at their protobuf numbers.
const OPTIONS: [&str; 5] = ["", "yes", "abstain", "no", "no_with_veto"];

#[derive(Deserialize)]
struct VoteRecord {
    options: Vec<OptionRecord>,
    metadata: String,
}

#[derive(Deserialize)]
struct OptionRecord {
    option: String,
    weight: String,
}

#[derive(Deserialize)]
struct ParamsRecord {
    min_deposit: Vec<CoinRecord>,
    #[serde(deserialize_with = "from_text")]
    max_deposit_period_nanos: i64,
    #[serde(deserialize_with = "from_text")]
    voting_period_nanos: i64,
    quorum: String,
    threshold: String,
    veto_threshold: String,
    min_initial_deposit_ratio: String,
    burn_vote_quorum: bool,
    burn_proposal_deposit_prevote: bool,
    burn_vote_veto: bool,
}

/// Answers a contract's query for one record. `store` is where x-gov has its
/// records.
pub(crate) fn one(
    view: &dyn KvRead,
    store: &[u8],
    method: &str,
    data: &[u8],
) -> wasm::Result<Vec<u8>> {
    let undefined = |text: String| wasm::Error::undefined(text);
    let no_id = || undefined("proposal id can not be 0".into());
    Ok(match method {
        "Proposal" => {
            let QueryProposalRequest { proposal_id: id } =
                request(data).map_err(plain)?;
            if id == 0 {
                return Err(no_id());
            }
            let map = map_prefix(store, "proposals", None);
            let record = view.get(&[&map[..], &id.to_be_bytes()].concat())?;
            let record = record.ok_or_else(|| {
                undefined(format!("proposal {id} doesn't exist"))
            })?;
            let chunks = map_prefix(store, "messages", Some(&id.to_be_bytes()));
            let found = from_json(&record)
                .and_then(|r| proposal(r, messages(view, &chunks)?));
            let proposal = Some(found.map_err(plain)?);
            QueryProposalResponse { proposal }.encode_to_vec()
        }
        "Vote" => {
            let QueryVoteRequest { proposal_id, voter } =
                request(data).map_err(plain)?;
            if proposal_id == 0 {
                return Err(no_id());
            }
            parse(&voter, "nibi")?;
            let map =
                map_prefix(store, "votes", Some(&proposal_id.to_be_bytes()));
            let record = view.get(&[&map, voter.as_bytes()].concat())?;
            let record = record.ok_or_else(|| {
                undefined(format!(
                    "voter: {voter} not found for proposal: {proposal_id}"
                ))
            })?;
            let record: VoteRecord = from_json(&record).map_err(plain)?;
            let options = record.options.into_iter().map(|o| {
                let option = OPTIONS
                    .iter()
                    .position(|name| *name == o.option && !name.is_empty())
                    .ok_or_else(|| {
                        let text = format!("unknown x-gov value {:?}", o.option);
                        wasm::Error::Store(text)
                    })?;
                Ok(WeightedVoteOption {
                    option: option as i32,
                    weight: o.weight,
                })
            });
            let vote = Some(Vote {
                proposal_id,
                voter,
                options: options.collect::<wasm::Result<_>>()?,
                metadata: record.metadata,
            });
            QueryVoteResponse { vote }.encode_to_vec()
        }
        _ => {
            let QueryParamsRequest { params_type } =
                request(data).map_err(plain)?;
            let record = view.get(&[store, b"params"].concat())?;
            let record: ParamsRecord =
                from_json(&record.unwrap_or_default()).map_err(plain)?;
            params(record, &params_type).ok_or_else(|| {
                undefined(format!("{params_type} is not a valid parameter type"))
            })?
        }
    })
}

/// All parameters, and one part of them again in a field of its own.
#[allow(deprecated)]
fn params(r: ParamsRecord, part: &str) -> Option<Vec<u8>> {
    let coin = |c: CoinRecord| Coin {
        denom: c.denom,
        amount: c.amount,
    };
    let p = Params {
        min_deposit: r.min_deposit.into_iter().map(coin).collect(),
        max_deposit_period: Some(nanos(r.max_deposit_period_nanos)),
        voting_period: Some(nanos(r.voting_period_nanos)),
        quorum: r.quorum,
        threshold: r.threshold,
        veto_threshold: r.veto_threshold,
        min_initial_deposit_ratio: r.min_initial_deposit_ratio,
        burn_vote_quorum: r.burn_vote_quorum,
        burn_proposal_deposit_prevote: r.burn_proposal_deposit_prevote,
        burn_vote_veto: r.burn_vote_veto,
    };
    let mut response = QueryParamsResponse::default();
    match part {
        "deposit" => {
            response.deposit_params = Some(DepositParams {
                min_deposit: p.min_deposit.clone(),
                max_deposit_period: p.max_deposit_period.clone(),
            })
        }
        "voting" => {
            response.voting_params = Some(VotingParams {
                voting_period: p.voting_period.clone(),
            })
        }
        "tallying" => {
            response.tally_params = Some(TallyParams {
                quorum: p.quorum.clone(),
                threshold: p.threshold.clone(),
                veto_threshold: p.veto_threshold.clone(),
            })
        }
        _ => return None,
    }
    response.params = Some(p);
    Some(response.encode_to_vec())
}
