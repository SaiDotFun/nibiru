use std::io::Read;

use cosmwasm_std::{
    from_json,
    testing::{mock_env, MockApi, MockQuerier},
    Binary, Deps, HexBinary, MemoryStorage, Order, QuerierWrapper, Storage,
};
use cw2::get_contract_version;
use cw3_fixed_multisig::state::{BALLOTS, PROPOSALS, PROPOSAL_COUNT};
use cw_utils::Threshold;
use flate2::read::GzDecoder;
use serde::Deserialize;

use crate::contract::{query, CONTRACT_NAME};
use crate::msg::QueryMsg;
use crate::state::{CONFIG, REJECT_THRESHOLD};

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
fn mainnet_1_0_1_state_loads() -> anyhow::Result<()> {
    for (name, dump, proposals, ballots, yes_weight) in [
        (
            "UD Ops",
            include_bytes!("../testdata/mainnet-ud-ops.json.gz").as_slice(),
            89,
            179,
            2,
        ),
        (
            "Treasury",
            include_bytes!("../testdata/mainnet-treasury.json.gz").as_slice(),
            255,
            670,
            3,
        ),
    ] {
        let mut data = Vec::new();
        GzDecoder::new(dump).read_to_end(&mut data)?;
        let dump: StateDump = from_json(data)?;
        assert_eq!(dump.models.len(), proposals + ballots + 3, "{name}");
        let mut storage = MemoryStorage::new();
        for model in dump.models {
            storage.set(model.key.as_slice(), model.value.as_slice());
        }

        let version = get_contract_version(&storage)?;
        assert_eq!(version.contract, CONTRACT_NAME, "{name}");
        assert_eq!(version.version, "1.0.1", "{name}");
        let querier = MockQuerier::<cosmwasm_std::Empty>::new(&[]);
        let deps = Deps {
            storage: &storage,
            api: &MockApi::default(),
            querier: QuerierWrapper::new(&querier),
        };
        let response = query(deps, mock_env(), QueryMsg::Config {})?;
        assert_eq!(
            response.as_slice(),
            storage.get(b"config").unwrap(),
            "{name}"
        );
        let config = CONFIG.load(&storage)?;
        assert!(config.proposal_deposit.is_none(), "{name}");
        assert_eq!(
            config.threshold,
            Threshold::AbsoluteCount { weight: yes_weight },
            "{name}"
        );
        assert_eq!(REJECT_THRESHOLD.may_load(&storage)?, None, "{name}");
        assert_eq!(PROPOSAL_COUNT.load(&storage)?, proposals as u64, "{name}");

        let decoded_proposals = PROPOSALS
            .range(&storage, None, None, Order::Ascending)
            .collect::<Result<Vec<_>, _>>()?;
        let decoded_ballots = BALLOTS
            .range(&storage, None, None, Order::Ascending)
            .collect::<Result<Vec<_>, _>>()?;
        assert_eq!(decoded_proposals.len(), proposals, "{name}");
        assert!(
            decoded_proposals
                .iter()
                .all(|(_, proposal)| proposal.deposit.is_none()),
            "{name}"
        );
        assert_eq!(decoded_ballots.len(), ballots, "{name}");
    }
    Ok(())
}
