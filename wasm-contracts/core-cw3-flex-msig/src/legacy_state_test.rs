use std::io::Read;

use cw3::{Status, VoteListResponse};
use cw3_fixed_multisig::state::{BALLOTS, PROPOSALS, PROPOSAL_COUNT};
use cw4::{Cw4Contract, Member};
use flate2::read::GzDecoder;
use nibiru_std::addr;
use nibiru_std::cw::{
    from_json,
    testing::{mock_env, mock_info, MockApi},
    Binary, Deps, DepsMut, HexBinary, MemoryStorage, Order, Storage, Timestamp,
};
use nibiru_std::cw2::get_contract_version;
use nibiru_std::cw_utils::Threshold;
use nibiru_std::multi_test::App;
use serde::Deserialize;

use crate::contract::{
    execute, migrate, query, CONTRACT_NAME, CONTRACT_VERSION,
};
use crate::contract_test::instantiate_group;
use crate::msg::{
    ExecuteMsg, MigrateMsg, ProposalListResponse, ProposalResponse, QueryMsg,
};
use crate::state::{
    ProposalBody, ProposalStatus, CONFIG, LEGACY_REJECT_THRESHOLD,
    MIGRATION_CURSOR, OPEN_IDS, PROPOSAL_BODIES, PROPOSAL_STATES,
};

#[derive(Deserialize)]
struct StateDump {
    models: Vec<Model>,
}

#[derive(Deserialize)]
struct Model {
    key: HexBinary,
    value: Binary,
}

#[test]
fn mainnet_1_0_1_state_migrates_in_steps() -> anyhow::Result<()> {
    for (dump, count, ballot_count, yes_weight, total_weight) in [
        (
            include_bytes!("../testdata/mainnet-ud-ops.json.gz").as_slice(),
            89,
            179,
            2,
            3,
        ),
        (
            include_bytes!("../testdata/mainnet-treasury.json.gz").as_slice(),
            255,
            670,
            3,
            7,
        ),
    ] {
        let mut data = Vec::new();
        GzDecoder::new(dump).read_to_end(&mut data)?;
        let dump: StateDump = from_json(data)?;
        assert_eq!(dump.models.len(), count + ballot_count + 3);
        let mut storage = MemoryStorage::new();
        for model in dump.models {
            storage.set(model.key.as_slice(), model.value.as_slice());
        }

        let version = get_contract_version(&storage)?;
        assert_eq!(version.contract, CONTRACT_NAME);
        assert_eq!(version.version, "1.0.1");
        assert_eq!(PROPOSAL_COUNT.load(&storage)?, count as u64);
        assert!(!LEGACY_REJECT_THRESHOLD.exists(&storage));
        let mut expected = vec![];
        let mut decoded_ballots = 0;
        let mut env = mock_env();
        env.block.height = 51_777_083;
        // All deadlines in these fixtures precede this time.
        env.block.time = Timestamp::from_seconds(1_798_000_000);
        for entry in PROPOSALS.range(&storage, None, None, Order::Ascending) {
            let (id, proposal) = entry?;
            assert!(proposal.deposit.is_none());
            let ballots = BALLOTS
                .prefix(id)
                .range(&storage, None, None, Order::Ascending)
                .collect::<Result<Vec<_>, _>>()?;
            decoded_ballots += ballots.len();
            expected.push((id, proposal, ballots));
        }
        assert_eq!(expected.len(), count);
        assert_eq!(decoded_ballots, ballot_count);

        let mut config = CONFIG.load(&storage)?;
        assert!(config.proposal_deposit.is_none());
        assert_eq!(
            config.threshold,
            Threshold::AbsoluteCount { weight: yes_weight }
        );
        // Point the captured config at a real local CW4 group for migration validation.
        let mut app = App::default();
        let caller = addr!("migrationcaller");
        let group = instantiate_group(
            &mut app,
            vec![Member {
                addr: caller.into(),
                weight: total_weight,
            }],
        )?;
        config.group_addr = Cw4Contract(group);
        CONFIG.save(&mut storage, &config)?;

        let api = MockApi::default();
        let mut deps = DepsMut {
            storage: &mut storage,
            api: &api,
            querier: app.wrap(),
        };
        migrate(
            deps.branch(),
            env.clone(),
            MigrateMsg {
                reject_threshold: yes_weight,
            },
        )?;
        assert_eq!(
            get_contract_version(deps.storage)?.version,
            CONTRACT_VERSION
        );
        assert_eq!(MIGRATION_CURSOR.load(deps.storage)?, 1);
        assert_eq!(
            PROPOSALS
                .range(deps.storage, None, None, Order::Ascending)
                .count(),
            count
        );

        let assert_proposals = |deps: Deps| -> anyhow::Result<()> {
            for (id, old, ballots) in &expected {
                let prop: ProposalResponse = from_json(query(
                    deps,
                    env.clone(),
                    QueryMsg::Proposal { proposal_id: *id },
                )?)?;
                assert_eq!(prop.id, *id);
                assert_eq!(prop.state.title, old.title);
                assert_eq!(prop.state.description, old.description);
                assert_eq!(prop.state.created.height, old.start_height);
                assert_eq!(prop.state.created.time, None);
                assert_eq!(
                    prop.status,
                    match old.current_status(&env.block, None) {
                        Status::Open => ProposalStatus::Open,
                        Status::Passed => ProposalStatus::Passed,
                        Status::Rejected => ProposalStatus::Rejected,
                        Status::Executed => ProposalStatus::Executed,
                        Status::Pending => unreachable!(),
                    },
                    "proposal {id}"
                );
                assert_eq!(prop.state.votes, old.votes);
                assert_eq!(prop.state.message_count as usize, old.msgs.len());
                let body: ProposalBody = from_json(query(
                    deps,
                    env.clone(),
                    QueryMsg::ProposalBody { proposal_id: *id },
                )?)?;
                assert_eq!(body.msgs, old.msgs);
                let votes: VoteListResponse = from_json(query(
                    deps,
                    env.clone(),
                    QueryMsg::ListVotes {
                        proposal_id: *id,
                        start_after: None,
                        limit: Some(30),
                    },
                )?)?;
                assert_eq!(votes.votes.len(), ballots.len());
                for (vote, (voter, ballot)) in votes.votes.iter().zip(ballots) {
                    assert_eq!(vote.voter, voter.as_str());
                    assert_eq!(vote.vote, ballot.vote);
                    assert_eq!(vote.weight, ballot.weight);
                }
            }
            Ok(())
        };

        assert_proposals(deps.as_ref())?;
        for limit in [1, 18, 50] {
            execute(
                deps.branch(),
                env.clone(),
                mock_info(caller, &[]),
                ExecuteMsg::MigrateProposals { limit },
            )?;
        }
        assert_eq!(MIGRATION_CURSOR.load(deps.storage)?, 70);
        assert!(PROPOSAL_STATES.has(deps.storage, 69));
        assert!(PROPOSALS.has(deps.storage, 70));
        assert_proposals(deps.as_ref())?;
        let mixed: ProposalListResponse = from_json(query(
            deps.as_ref(),
            env.clone(),
            QueryMsg::ListProposals {
                start_after: Some(67),
                limit: Some(4),
            },
        )?)?;
        assert_eq!(mixed.proposal_count, count as u64);
        assert_eq!(
            mixed
                .proposals
                .iter()
                .map(|prop| prop.id)
                .collect::<Vec<_>>(),
            [68, 69, 70, 71]
        );

        while MIGRATION_CURSOR.load(deps.storage)? <= count as u64 {
            execute(
                deps.branch(),
                env.clone(),
                mock_info(caller, &[]),
                ExecuteMsg::MigrateProposals { limit: 29 },
            )?;
        }
        execute(
            deps.branch(),
            env.clone(),
            mock_info(caller, &[]),
            ExecuteMsg::MigrateProposals { limit: 1 },
        )?;
        assert_proposals(deps.as_ref())?;
        assert!(PROPOSALS.is_empty(deps.storage));
        assert!(BALLOTS.is_empty(deps.storage));
        assert_eq!(
            PROPOSAL_BODIES
                .range(deps.storage, None, None, Order::Ascending)
                .count(),
            count
        );
        let open_ids = OPEN_IDS.load(deps.storage)?;
        let passed = expected
            .iter()
            .filter_map(|(id, proposal, _)| {
                (proposal.status == Status::Passed).then_some(*id)
            })
            .collect::<Vec<_>>();
        assert_eq!(open_ids, passed);
    }
    Ok(())
}
