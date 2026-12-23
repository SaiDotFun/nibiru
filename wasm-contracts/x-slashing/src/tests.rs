use std::cell::RefCell;
use std::collections::BTreeMap;
use std::rc::Rc;

use nibiru_std::cw::testing::{
    mock_env, mock_info, MockApi, MockQuerier, MockStorage,
};
use nibiru_std::cw::{
    from_json, to_json_binary, Binary, ContractResult, CosmosMsg, Decimal, Env,
    Event, HexBinary, Int128, Int64, Order, OwnedDeps, Reply, Response, Storage,
    SubMsgResponse, SubMsgResult, SystemResult, Timestamp, Uint128, WasmMsg,
    WasmQuery,
};
use nibiru_std::xcontract::HostQuery;
use serde::Deserialize;
use sha2::{Digest, Sha256};

use crate::contract::{
    bech32_address, execute, instantiate, query, reply, sudo,
};
use crate::error::ContractError;
use crate::msg::*;
use crate::staking::{
    ConsensusStatus, StakingExecute, StakingQuery, UnjailInfo,
};

const STAKING: &str = "staking";
const GOV: &str = "gov";
const DOUBLE_SIGN_END: i128 = 253_402_300_799 * 1_000_000_000;

type Deps = OwnedDeps<MockStorage, MockApi, MockQuerier<HostQuery>, HostQuery>;

/// What the x/staking contract would answer.
#[derive(Default)]
struct Staking {
    validators: Vec<Binary>,
    status: Vec<u8>,
    unjail: Option<UnjailInfo>,
}

struct Chain {
    deps: Deps,
    env: Env,
    staking: Rc<RefCell<Staking>>,
}

impl Chain {
    fn new(validators: Vec<Binary>, msg: InstantiateMsg) -> Self {
        let staking = Rc::new(RefCell::new(Staking {
            status: vec![b'.'; validators.len()],
            validators,
            unjail: None,
        }));
        let answers = staking.clone();
        let mut querier = MockQuerier::<HostQuery>::new(&[])
            .with_custom_handler(|HostQuery::XContract { role }| {
                assert_eq!(role, "x/staking");
                SystemResult::Ok(ContractResult::Ok(
                    to_json_binary(STAKING).unwrap(),
                ))
            });
        querier.update_wasm(move |request| {
            let WasmQuery::Smart { contract_addr, msg } = request else {
                panic!("unexpected query {request:?}");
            };
            assert_eq!(contract_addr, STAKING);
            let staking = answers.borrow();
            let answer = match from_json(msg).unwrap() {
                StakingQuery::ConsensusStatus { addresses } => to_json_binary(
                    &addresses
                        .iter()
                        .map(|a| staking.status(a))
                        .collect::<Vec<_>>(),
                ),
                StakingQuery::UnjailInfo { .. } => {
                    to_json_binary(&staking.unjail)
                }
            };
            SystemResult::Ok(ContractResult::Ok(answer.unwrap()))
        });
        let mut chain = Self {
            deps: OwnedDeps {
                storage: MockStorage::default(),
                api: MockApi::default(),
                querier,
                custom_query_type: std::marker::PhantomData,
            },
            env: mock_env(),
            staking,
        };
        instantiate(
            chain.deps.as_mut(),
            chain.env.clone(),
            mock_info("host", &[]),
            msg,
        )
        .unwrap();
        chain
    }

    fn at(&mut self, height: i64, time_ns: i64) {
        self.env.block.height = height as u64;
        self.env.block.time = Timestamp::from_nanos(time_ns as u64);
    }

    fn sudo(
        &mut self,
        votes: Vec<Vote>,
        evidence: Vec<Equivocation>,
    ) -> Result<Response, ContractError> {
        sudo(
            self.deps.as_mut(),
            self.env.clone(),
            SudoMsg::BeginBlock {
                votes,
                evidence,
                evidence_max_age: Some(EvidenceMaxAge {
                    blocks: Int64::new(15),
                    duration_ns: Int64::new(30_000_000_000),
                }),
            },
        )
    }

    fn execute(
        &mut self,
        sender: &str,
        msg: ExecuteMsg,
    ) -> Result<Response, ContractError> {
        execute(
            self.deps.as_mut(),
            self.env.clone(),
            mock_info(sender, &[]),
            msg,
        )
    }

    fn reply(&mut self, burned: &str) -> Result<Response, ContractError> {
        let data = format!("\"{burned}\"");
        // MsgExecuteContractResponse: field 1, length, bytes.
        let mut wrapped = vec![10, data.len() as u8];
        wrapped.extend_from_slice(data.as_bytes());
        reply(
            self.deps.as_mut(),
            self.env.clone(),
            Reply {
                id: 1,
                result: SubMsgResult::Ok(SubMsgResponse {
                    events: vec![],
                    data: Some(wrapped.into()),
                }),
            },
        )
    }

    fn ask<T: serde::de::DeserializeOwned>(&self, msg: QueryMsg) -> T {
        from_json(query(self.deps.as_ref(), self.env.clone(), msg).unwrap())
            .unwrap()
    }

    fn info(&self, validator: &Binary) -> SigningInfo {
        let address = address(validator);
        self.ask::<SigningInfoResponse>(QueryMsg::SigningInfo { address })
            .info
    }

    fn slots(&self, validator: &Binary) -> Vec<Int64> {
        self.ask(QueryMsg::MissedSlots {
            address: address(validator),
        })
    }

    fn records(&self) -> BTreeMap<Vec<u8>, Vec<u8>> {
        self.deps
            .storage
            .range(None, None, Order::Ascending)
            .collect()
    }
}

impl Staking {
    fn status(&self, address: &Binary) -> ConsensusStatus {
        let position = self.validators.iter().position(|v| v == address);
        let letter = position.map_or(b'x', |i| self.status[i]);
        ConsensusStatus {
            found: letter != b'x',
            jailed: matches!(letter, b'j' | b'b'),
            unbonded: matches!(letter, b'u' | b'b'),
        }
    }
}

fn address(validator: &Binary) -> String {
    bech32_address(&validator.to_array().unwrap())
}

/// The staking message of a response, if it has one.
fn staking_message(response: &Response) -> Option<StakingExecute> {
    assert!(response.messages.len() <= 1);
    response.messages.first().map(|sub| {
        let CosmosMsg::Wasm(WasmMsg::Execute {
            contract_addr, msg, ..
        }) = &sub.msg
        else {
            panic!("unexpected message {:?}", sub.msg);
        };
        assert_eq!(contract_addr, STAKING);
        from_json(msg).unwrap()
    })
}

fn event_line(event: &Event) -> String {
    let mut line = event.ty.clone();
    for attribute in &event.attributes {
        line += &format!(" {}={}", attribute.key, attribute.value);
    }
    line
}

// --- Replay of the history recorded from the Go keepers ---

#[derive(Deserialize)]
struct Trace {
    params: TraceParams,
    validators: Vec<String>,
    operators: Vec<String>,
    blocks: Vec<TraceBlock>,
}

#[derive(Deserialize)]
struct TraceParams {
    window: i64,
    min: Decimal,
    jail: i64,
    double: Decimal,
    down: Decimal,
}

#[derive(Deserialize)]
struct TraceBlock {
    height: i64,
    time: i64,
    status: String,
    votes: Vec<(usize, i64, i64)>,
    evidence: Vec<(usize, i64, i64, i64)>,
    slashes: Vec<TraceSlash>,
    events: Vec<String>,
    state: String,
    writes: (usize, usize),
    txs: Vec<TraceTx>,
}

#[derive(Deserialize)]
struct TraceSlash {
    validator: usize,
    height: i64,
    power: i64,
    fraction: Decimal,
    jail: bool,
    burned: String,
    status: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "lowercase")]
enum TraceTx {
    Bonded(usize),
    Params(TraceParams),
    Unjail(TraceUnjail),
}

#[derive(Deserialize)]
struct TraceUnjail {
    validator: usize,
    jailed: bool,
    minimum: Uint128,
    #[serde(rename = "self")]
    self_delegation: Option<Uint128>,
    error: String,
}

impl From<TraceParams> for Params {
    fn from(p: TraceParams) -> Self {
        Self {
            signed_blocks_window: Int64::new(p.window),
            min_signed_per_window: p.min,
            downtime_jail_duration_ns: Int64::new(p.jail),
            slash_fraction_double_sign: p.double,
            slash_fraction_downtime: p.down,
        }
    }
}

/// The text the Go recorder hashes.
fn digest(chain: &Chain) -> String {
    let mut text = String::new();
    for (i, validator) in chain.staking.borrow().validators.iter().enumerate() {
        let info = query(
            chain.deps.as_ref(),
            chain.env.clone(),
            QueryMsg::SigningInfo {
                address: address(validator),
            },
        );
        let Ok(info) = info else { continue };
        let SigningInfo {
            start_height,
            index_offset,
            jailed_until_ns,
            tombstoned,
            missed_blocks_counter,
        } = from_json::<SigningInfoResponse>(info).unwrap().info;
        let jailed = jailed_until_ns.i128();
        let slots: Vec<String> = chain
            .slots(validator)
            .iter()
            .map(|s| s.to_string())
            .collect();
        text += &format!(
            "{i} {start_height} {index_offset} {}.{} {tombstoned} \
             {missed_blocks_counter} [{}]\n",
            jailed.div_euclid(1_000_000_000),
            jailed.rem_euclid(1_000_000_000),
            slots.join(" ")
        );
    }
    let evidence: Vec<EvidenceResponse> = chain.ask(QueryMsg::AllEvidence {
        start_after: None,
        limit: Some(1_000),
    });
    for item in evidence {
        text += &format!("{}\n", item.hash.to_hex());
    }
    HexBinary::from(&Sha256::digest(text)[..8]).to_hex()
}

/// Net changed records and their key and value bytes.
fn writes(
    before: &BTreeMap<Vec<u8>, Vec<u8>>,
    after: &BTreeMap<Vec<u8>, Vec<u8>>,
) -> (usize, usize) {
    let changed = after
        .iter()
        .filter(|(key, value)| before.get(*key) != Some(value))
        .map(|(key, value)| key.len() + value.len());
    let removed = before
        .keys()
        .filter(|key| !after.contains_key(*key))
        .map(|key| key.len());
    changed
        .chain(removed)
        .fold((0, 0), |(count, bytes), size| (count + 1, bytes + size))
}

/// Replays a trace and returns the writes per block, Go's then ours.
fn replay(trace: Trace) -> Vec<((usize, usize), (usize, usize))> {
    let validators: Vec<Binary> = trace
        .validators
        .iter()
        .map(|v| HexBinary::from_hex(v).unwrap().into())
        .collect();
    let mut chain = Chain::new(
        validators.clone(),
        InstantiateMsg {
            authority: GOV.to_string(),
            params: trace.params.into(),
            signing_infos: vec![],
            evidence: vec![],
        },
    );
    let mut sizes = vec![];
    for block in trace.blocks {
        let height = block.height;
        chain.at(height, block.time);
        // Validators created later are unknown to staking for now.
        let letters = |status: &str| {
            let mut letters = status.as_bytes().to_vec();
            letters.resize(validators.len(), b'x');
            letters
        };
        chain.staking.borrow_mut().status = letters(&block.status);

        let votes = block.votes.iter().map(|(i, power, signed)| Vote {
            address: validators[*i].clone(),
            power: Int64::new(*power),
            signed: *signed == 1,
        });
        let evidence =
            block
                .evidence
                .iter()
                .map(|(i, height, time, power)| Equivocation {
                    consensus_address: validators[*i].clone(),
                    height: Int64::new(*height),
                    time_ns: Int128::new((*time).into()),
                    power: Int64::new(*power),
                });
        let before = chain.records();
        let mut response =
            chain.sudo(votes.collect(), evidence.collect()).unwrap();
        let mut events: Vec<String> =
            response.events.iter().map(event_line).collect();
        for slash in &block.slashes {
            assert_eq!(
                staking_message(&response),
                Some(StakingExecute::Slash {
                    consensus_address: validators[slash.validator].clone(),
                    infraction_height: Int64::new(slash.height),
                    power: Int64::new(slash.power),
                    fraction: slash.fraction,
                    jail: slash.jail,
                }),
                "height {height}"
            );
            chain.staking.borrow_mut().status = letters(&slash.status);
            response = chain.reply(&slash.burned).unwrap();
            events.extend(response.events.iter().map(event_line));
        }
        assert_eq!(staking_message(&response), None, "height {height}");
        assert_eq!(events, block.events, "height {height}");
        assert_eq!(digest(&chain), block.state, "height {height}");
        sizes.push((block.writes, writes(&before, &chain.records())));

        for tx in block.txs {
            match tx {
                TraceTx::Bonded(i) => {
                    let hook = Hook::AfterValidatorBonded {
                        validator: String::new(),
                        cons_addr: address(&validators[i]),
                    };
                    sudo(
                        chain.deps.as_mut(),
                        chain.env.clone(),
                        SudoMsg::Hook(hook),
                    )
                    .unwrap();
                }
                TraceTx::Params(params) => {
                    let params = params.into();
                    chain
                        .execute(GOV, ExecuteMsg::UpdateParams { params })
                        .unwrap();
                }
                TraceTx::Unjail(attempt) => {
                    let consensus_address =
                        validators[attempt.validator].clone();
                    chain.staking.borrow_mut().unjail = Some(UnjailInfo {
                        consensus_address: consensus_address.clone(),
                        jailed: attempt.jailed,
                        min_self_delegation: attempt.minimum,
                        self_delegation: attempt.self_delegation,
                    });
                    let sender = &trace.operators[attempt.validator];
                    let result = chain.execute(sender, ExecuteMsg::Unjail {});
                    let error = match result {
                        Ok(response) => {
                            assert_eq!(
                                staking_message(&response),
                                Some(StakingExecute::Unjail {
                                    consensus_address
                                })
                            );
                            String::new()
                        }
                        Err(error) => error.to_string(),
                    };
                    assert_eq!(error, attempt.error, "height {height}");
                }
            }
        }
    }
    sizes
}

#[test]
fn matches_the_recorded_go_history() {
    let trace =
        serde_json::from_str(include_str!("../testdata/parity.json")).unwrap();
    replay(trace);
}

/// Replays the longer histories that parity_test.go writes to
/// X_SLASHING_TRACES and prints the storage written per block.
#[test]
#[ignore = "needs X_SLASHING_TRACES"]
fn matches_long_go_histories() {
    let dir = std::env::var("X_SLASHING_TRACES").unwrap();
    let mut files: Vec<_> = std::fs::read_dir(dir)
        .unwrap()
        .map(|entry| entry.unwrap().path())
        .collect();
    files.sort();
    assert!(!files.is_empty());
    for path in files {
        let trace: Trace =
            serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
        let sizes = replay(trace);
        // The second half has a full window in the steady histories.
        let tail = &sizes[sizes.len() / 2..];
        let mean = |f: &dyn Fn(&((usize, usize), (usize, usize))) -> usize| {
            tail.iter().map(f).sum::<usize>() as f64 / tail.len() as f64
        };
        println!(
            "{}: Go {:.2} records {:.0} bytes, contract {:.2} records {:.0} \
             bytes per block",
            path.file_stem().unwrap().to_string_lossy(),
            mean(&|s| s.0 .0),
            mean(&|s| s.0 .1),
            mean(&|s| s.1 .0),
            mean(&|s| s.1 .1),
        );
    }
}

/// The Go adapter in x/slashing checks the same file against its own types.
#[test]
fn agrees_with_the_go_adapter_on_the_message_format() {
    #[derive(Deserialize)]
    struct Host {
        sudo: Vec<serde_json::Value>,
        execute: Vec<serde_json::Value>,
        signing_infos: serde_json::Value,
        all_evidence: serde_json::Value,
    }
    fn round_trip<T>(value: &serde_json::Value)
    where
        T: serde::de::DeserializeOwned + serde::Serialize,
    {
        let parsed: T = from_json(value.to_string().as_bytes()).unwrap();
        assert_eq!(&serde_json::to_value(parsed).unwrap(), value);
    }
    let host: Host =
        serde_json::from_str(include_str!("../testdata/host.json")).unwrap();
    host.sudo.iter().for_each(round_trip::<SudoMsg>);
    host.execute.iter().for_each(round_trip::<ExecuteMsg>);
    round_trip::<Vec<SigningInfoResponse>>(&host.signing_infos);
    round_trip::<Vec<EvidenceResponse>>(&host.all_evidence);
}

// --- Cases the recorded history does not reach ---

fn params(window: i64, min: Decimal) -> Params {
    Params {
        signed_blocks_window: Int64::new(window),
        min_signed_per_window: min,
        downtime_jail_duration_ns: Int64::new(600),
        slash_fraction_double_sign: Decimal::percent(5),
        slash_fraction_downtime: Decimal::permille(1),
    }
}

fn validator(id: u8) -> Binary {
    Binary::from(vec![id; 20])
}

fn signing_info(offset: i64, missed: i64) -> SigningInfo {
    SigningInfo {
        start_height: Int64::zero(),
        index_offset: Int64::new(offset),
        jailed_until_ns: Int128::zero(),
        tombstoned: false,
        missed_blocks_counter: Int64::new(missed),
    }
}

fn genesis(info: SigningInfo, missed_slots: &[i64]) -> InstantiateMsg {
    InstantiateMsg {
        authority: GOV.to_string(),
        params: params(4, Decimal::percent(50)),
        signing_infos: vec![GenesisSigningInfo {
            consensus_address: validator(1),
            info,
            missed_slots: missed_slots.iter().map(|s| Int64::new(*s)).collect(),
        }],
        evidence: vec![],
    }
}

fn vote(id: u8, signed: bool) -> Vote {
    Vote {
        address: validator(id),
        power: Int64::new(10),
        signed,
    }
}

#[test]
fn imported_window_punishes_on_the_first_vote() {
    // Slots 0 and 1 hold misses, and the next vote goes to slot 2. A third
    // miss is over the limit of two.
    let mut chain =
        Chain::new(vec![validator(1)], genesis(signing_info(6, 2), &[0, 1]));
    chain.at(100, 1_000);
    let response = chain.sudo(vec![vote(1, false)], vec![]).unwrap();
    assert_eq!(
        staking_message(&response),
        Some(StakingExecute::Slash {
            consensus_address: validator(1),
            infraction_height: Int64::new(98),
            power: Int64::new(10),
            fraction: Decimal::permille(1),
            jail: true,
        })
    );
    chain.reply("7").unwrap();
    let info = chain.info(&validator(1));
    assert_eq!(info.jailed_until_ns, Int128::new(1_600));
    assert_eq!(info.index_offset, Int64::zero());
    assert!(chain.slots(&validator(1)).is_empty());
}

#[test]
fn signed_blocks_write_nothing_and_absence_freezes_the_window() {
    let mut chain =
        Chain::new(vec![validator(1)], genesis(signing_info(6, 1), &[0]));
    chain.at(100, 1_000);
    chain.sudo(vec![vote(1, true)], vec![]).unwrap();
    let before = chain.records();
    chain.at(101, 1_001);
    chain.sudo(vec![vote(1, true)], vec![]).unwrap();
    assert_eq!(chain.records(), before);
    assert_eq!(chain.info(&validator(1)).index_offset, Int64::new(8));

    // Outside the set the offset stays, then continues at the same slot.
    for height in 102..110 {
        chain.at(height, 1_002);
        chain.sudo(vec![], vec![]).unwrap();
        assert_eq!(chain.info(&validator(1)).index_offset, Int64::new(8));
    }
    chain.at(110, 1_010);
    chain.sudo(vec![vote(1, true)], vec![]).unwrap();
    // Offset 8 is slot 0, so the old miss expires here.
    assert_eq!(chain.info(&validator(1)), signing_info(9, 0));
    assert!(chain.slots(&validator(1)).is_empty());
}

#[test]
fn a_validator_unknown_to_staking_is_counted_but_not_slashed() {
    let mut chain = Chain::new(vec![], genesis(signing_info(6, 2), &[0, 1]));
    chain.at(100, 1_000);
    let response = chain.sudo(vec![vote(1, false)], vec![]).unwrap();
    assert_eq!(staking_message(&response), None);
    assert_eq!(chain.info(&validator(1)), signing_info(7, 3));
}

#[test]
fn a_vote_without_signing_info_fails_the_block() {
    let mut chain =
        Chain::new(vec![validator(2)], genesis(signing_info(0, 0), &[]));
    chain.at(100, 1_000);
    let error = chain.sudo(vec![vote(2, true)], vec![]).unwrap_err();
    assert!(matches!(error, ContractError::MissingSigningInfo(_)));
}

#[test]
fn a_failed_or_empty_staking_reply_fails_the_block() {
    let mut chain =
        Chain::new(vec![validator(1)], genesis(signing_info(6, 2), &[0, 1]));
    chain.at(100, 1_000);
    chain.sudo(vec![vote(1, false)], vec![]).unwrap();
    let pending = chain.records();
    for result in [
        SubMsgResult::Err("broken".to_string()),
        SubMsgResult::Ok(SubMsgResponse {
            events: vec![],
            data: None,
        }),
    ] {
        let mut fresh = MockStorage::default();
        for (key, value) in &pending {
            fresh.set(key, value);
        }
        chain.deps.storage = fresh;
        let error = reply(
            chain.deps.as_mut(),
            chain.env.clone(),
            Reply { id: 1, result },
        )
        .unwrap_err();
        assert!(matches!(error, ContractError::StakingReply(_)));
    }
}

#[test]
fn only_the_authority_can_change_valid_params() {
    let mut chain =
        Chain::new(vec![validator(1)], genesis(signing_info(0, 0), &[]));
    let update = ExecuteMsg::UpdateParams {
        params: params(8, Decimal::one()),
    };
    let error = chain.execute(STAKING, update.clone()).unwrap_err();
    assert_eq!(error, ContractError::Unauthorized(STAKING.to_string()));
    chain.execute(GOV, update).unwrap();
    let invalid = ExecuteMsg::UpdateParams {
        params: params(0, Decimal::one()),
    };
    let error = chain.execute(GOV, invalid).unwrap_err();
    assert!(matches!(error, ContractError::InvalidParams(_)));
}

#[test]
fn unjail_needs_a_validator_and_ignores_missing_signing_info() {
    let mut chain =
        Chain::new(vec![validator(2)], genesis(signing_info(0, 0), &[]));
    let error = chain.execute("op", ExecuteMsg::Unjail {}).unwrap_err();
    assert_eq!(error, ContractError::NoValidatorForAddress);
    // Validator 2 never bonded, so it has no signing info.
    chain.staking.borrow_mut().unjail = Some(UnjailInfo {
        consensus_address: validator(2),
        jailed: true,
        min_self_delegation: Uint128::one(),
        self_delegation: Some(Uint128::one()),
    });
    let response = chain.execute("op", ExecuteMsg::Unjail {}).unwrap();
    assert!(staking_message(&response).is_some());
}

#[test]
fn import_rejects_a_counter_that_disagrees_with_the_window() {
    let mut deps = Chain::new(vec![], genesis(signing_info(0, 0), &[])).deps;
    deps.storage = MockStorage::default();
    for (info, slots) in [
        (signing_info(6, 1), vec![0, 1]),
        (signing_info(6, 1), vec![-1]),
        (signing_info(-1, 0), vec![]),
    ] {
        let error = instantiate(
            deps.as_mut(),
            mock_env(),
            mock_info("host", &[]),
            genesis(info, &slots),
        )
        .unwrap_err();
        assert!(matches!(error, ContractError::InvalidRecord { .. }));
    }
}

#[test]
fn double_sign_tombstones_once() {
    let mut chain =
        Chain::new(vec![validator(1)], genesis(signing_info(0, 0), &[]));
    chain.at(100, 1_000);
    let item = Equivocation {
        consensus_address: validator(1),
        height: Int64::new(99),
        time_ns: Int128::new(900),
        power: Int64::new(10),
    };
    let response = chain.sudo(vec![], vec![item.clone(), item]).unwrap();
    assert!(staking_message(&response).is_some());
    let response = chain.reply("5").unwrap();
    assert_eq!(staking_message(&response), None);
    let info = chain.info(&validator(1));
    assert!(info.tombstoned);
    assert_eq!(info.jailed_until_ns, Int128::new(DOUBLE_SIGN_END));
}

#[test]
fn minimum_signed_rounds_ties_to_even() {
    // Half of 5 is 2.5, which rounds to 2. Half of 7 is 3.5, which rounds to 4.
    for (window, max_missed) in [(4, 2), (5, 3), (7, 3), (35_000, 17_500)] {
        let params = params(window, Decimal::percent(50));
        assert_eq!(params.max_missed(), max_missed);
    }
}

/// The native genesis of `chain`, as the host exports it.
fn export(chain: &Chain) -> Vec<GenesisSigningInfo> {
    let infos: Vec<SigningInfoResponse> = chain.ask(QueryMsg::SigningInfos {
        start_after: None,
        limit: None,
    });
    infos
        .into_iter()
        .map(|record| GenesisSigningInfo {
            consensus_address: crate::contract::parse_bech32(&record.address)
                .unwrap()
                .to_vec()
                .into(),
            missed_slots: chain.ask(QueryMsg::MissedSlots {
                address: record.address,
            }),
            info: record.info,
        })
        .collect()
}

#[test]
fn settled_restore_equals_import_of_its_export() {
    // Validator 1 misses blocks while counted, validator 2 leaves the set.
    let mut msg = genesis(signing_info(6, 1), &[0]);
    msg.params = params(10, Decimal::percent(10));
    msg.signing_infos.push(GenesisSigningInfo {
        consensus_address: validator(2),
        info: signing_info(3, 0),
        missed_slots: vec![],
    });
    let mut chain = Chain::new(vec![validator(1), validator(2)], msg.clone());
    for height in 100..106 {
        chain.at(height, 1_000 + height);
        let mut votes = vec![vote(1, height % 2 == 0)];
        if height < 103 {
            votes.push(vote(2, true));
        }
        chain.sudo(votes, vec![]).unwrap();
    }
    let exported = export(&chain);
    assert_eq!(exported[0].info, signing_info(12, 3));
    assert_eq!(exported[1].info, signing_info(6, 0));

    // What the native genesis maps to.
    let imported =
        Chain::new(vec![], InstantiateMsg { signing_infos: exported.clone(), ..msg });

    // The raw restore, settled at the next height.
    chain.at(106, 2_000);
    sudo(chain.deps.as_mut(), chain.env.clone(), SudoMsg::Settle {}).unwrap();
    assert_eq!(chain.records(), imported.records());
    assert_eq!(export(&chain), exported);

    // Counting continues where it stopped.
    chain.sudo(vec![vote(1, false)], vec![]).unwrap();
    assert_eq!(chain.info(&validator(1)), signing_info(13, 4));
}

#[test]
fn settle_refuses_a_height_before_the_window_base() {
    let mut chain =
        Chain::new(vec![validator(1)], genesis(signing_info(0, 0), &[]));
    chain.at(100, 1_000);
    chain.sudo(vec![vote(1, true)], vec![]).unwrap();
    chain.at(50, 1_000);
    let err = sudo(chain.deps.as_mut(), chain.env.clone(), SudoMsg::Settle {})
        .unwrap_err();
    assert!(err.to_string().contains("before"), "{err}");
}
