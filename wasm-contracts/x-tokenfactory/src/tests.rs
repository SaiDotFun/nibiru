use super::*;
use msg::HostMsg;
use nibiru_std::cw::{
    coins, from_json,
    testing::{mock_env, mock_info, MockApi, MockQuerier, MockStorage},
    ContractResult, CosmosMsg, Empty, OwnedDeps, Querier, QuerierResult,
    QueryRequest, SystemResult,
};

const GOV: &str = "gov";
const ROOT: &str = "root";
const OPER: &str = "oper";
const NUSD: &str = "tf/root/nusd";

/// Answers the sudoers query as the native allowlist does, in JSON.
struct Host(MockQuerier);

impl Querier for Host {
    fn raw_query(&self, request: &[u8]) -> QuerierResult {
        let Ok(QueryRequest::<Empty>::Stargate { path, .. }) =
            from_json(request)
        else {
            return self.0.raw_query(request);
        };
        assert_eq!(path, nibiru_std::sudo::QUERY_SUDOERS_PATH);
        SystemResult::Ok(ContractResult::Ok(Binary::from(
            br#"{"sudoers":{"root":"root","roles":[
                {"role":"chain_params","members":["params"]},
                {"role":"tf_oper","members":["oper"]}]}}"#,
        )))
    }

    fn module_kv_read(&self, request: &[u8]) -> StdResult<Vec<u8>> {
        self.0.module_kv_read(request)
    }
}

type TestDeps = OwnedDeps<MockStorage, MockApi, Host>;

fn params(gas: u64) -> Params {
    Params {
        denom_creation_gas_consume: gas.into(),
    }
}

fn record(denom: &str, admin: &str) -> DenomRecord {
    DenomRecord {
        denom: denom.into(),
        admin: admin.into(),
    }
}

/// Instantiates the contract, then writes the records the host imports.
fn setup(denoms: Vec<DenomRecord>) -> TestDeps {
    let mut querier = MockQuerier::new(&[]);
    querier.update_ext_raw(|module, key| {
        assert_eq!(module, Module::Bank);
        Ok((key == b"\x01tf/root/claimed").then(|| Binary::from(b"metadata")))
    });
    let mut deps = OwnedDeps {
        storage: MockStorage::default(),
        api: MockApi::default(),
        querier: Host(querier),
        custom_query_type: Default::default(),
    };
    let msg = InstantiateMsg {
        authority: GOV.into(),
    };
    instantiate(deps.as_mut(), mock_env(), mock_info("creator", &[]), msg)
        .unwrap();
    PARAMS.save(&mut deps.storage, &params(4_000_000)).unwrap();
    for DenomRecord { denom, admin } in denoms {
        ADMINS.save(&mut deps.storage, &denom, &admin).unwrap();
    }
    deps
}

/// Runs a message and returns the host operations it emits.
fn run(
    deps: &mut TestDeps,
    sender: &str,
    msg: ExecuteMsg,
) -> Result<Vec<HostMsg>, ContractError> {
    let response =
        execute(deps.as_mut(), mock_env(), mock_info(sender, &[]), msg)?;
    Ok(response
        .messages
        .into_iter()
        .map(|sub| match sub.msg {
            CosmosMsg::Custom(msg) => msg,
            other => panic!("unexpected message: {other:?}"),
        })
        .collect())
}

fn ask<T: serde::de::DeserializeOwned>(deps: &TestDeps, msg: QueryMsg) -> T {
    from_json(query(deps.as_ref(), mock_env(), msg).unwrap()).unwrap()
}

fn create(subdenom: &str) -> ExecuteMsg {
    ExecuteMsg::CreateDenom {
        subdenom: subdenom.into(),
    }
}

fn mint(denom: &str, amount: u32, to: Option<&str>) -> ExecuteMsg {
    ExecuteMsg::Mint {
        denom: denom.into(),
        amount: amount.into(),
        mint_to: to.map(Into::into),
    }
}

fn burn_from(denom: &str, amount: u32, from: Option<&str>) -> ExecuteMsg {
    ExecuteMsg::Burn {
        denom: denom.into(),
        amount: amount.into(),
        burn_from: from.map(Into::into),
    }
}

fn change_admin(denom: &str, new_admin: &str) -> ExecuteMsg {
    ExecuteMsg::ChangeAdmin {
        denom: denom.into(),
        new_admin: new_admin.into(),
    }
}

#[test]
fn create_denom_requires_gov_root_or_tf_oper() {
    let mut deps = setup(vec![]);
    for sender in [GOV, ROOT, OPER] {
        let denom = format!("tf/{sender}/nusd");
        assert_eq!(
            run(&mut deps, sender, create("nusd")).unwrap(),
            [HostMsg::SetDenomMetadata {
                metadata: default_metadata(&denom)
            }]
        );
        assert_eq!(
            ask::<DenomRecord>(
                &deps,
                QueryMsg::Denom {
                    denom: denom.clone()
                }
            ),
            record(&denom, sender)
        );
    }
    // Members of other roles have no access.
    for sender in ["params", "stranger"] {
        assert!(matches!(
            run(&mut deps, sender, create("nusd")),
            Err(ContractError::CannotCreate { .. })
        ));
    }
}

#[test]
fn create_denom_rejects_bad_and_claimed_names() {
    let mut deps = setup(vec![]);
    for subdenom in ["", "a/b"] {
        assert!(matches!(
            run(&mut deps, ROOT, create(subdenom)),
            Err(ContractError::InvalidDenom(_))
        ));
    }
    run(&mut deps, ROOT, create("nusd")).unwrap();
    // The second name has bank metadata that this contract did not write.
    for subdenom in ["nusd", "claimed"] {
        assert!(matches!(
            run(&mut deps, ROOT, create(subdenom)),
            Err(ContractError::AlreadyRegistered(_))
        ));
    }
}

#[test]
fn change_admin_moves_every_admin_right() {
    let mut deps = setup(vec![record(NUSD, ROOT)]);
    assert!(matches!(
        run(&mut deps, "stranger", change_admin(NUSD, "stranger")),
        Err(ContractError::CannotChangeAdmin { .. })
    ));
    assert_eq!(
        run(&mut deps, ROOT, change_admin("tf/root/none", "new")),
        Err(ContractError::DenomNotFound("tf/root/none".into()))
    );
    assert!(matches!(
        run(&mut deps, ROOT, change_admin(NUSD, "")),
        Err(ContractError::Std(_))
    ));
    // Uppercase bech32 is stored as given and names the same account.
    assert_eq!(run(&mut deps, ROOT, change_admin(NUSD, "NEW")).unwrap(), []);
    assert_eq!(load_admin(&deps.storage, NUSD).unwrap(), "NEW");

    let metadata = default_metadata(NUSD);
    for msg in [
        mint(NUSD, 1, None),
        burn_from(NUSD, 1, None),
        ExecuteMsg::SetDenomMetadata { metadata },
    ] {
        assert!(matches!(
            run(&mut deps, ROOT, msg.clone()),
            Err(ContractError::NotAdmin { .. })
        ));
        assert_eq!(run(&mut deps, "new", msg).unwrap().len(), 1);
    }
}

#[test]
fn mint_and_burn_default_to_the_sender() {
    let mut deps = setup(vec![record(NUSD, ROOT)]);
    for (address, want) in
        [(None, ROOT), (Some("other"), "other"), (Some("OTHER"), "other")]
    {
        assert_eq!(
            run(&mut deps, ROOT, mint(NUSD, 69_420, address)).unwrap(),
            [HostMsg::Mint {
                denom: NUSD.into(),
                amount: 69_420u32.into(),
                to: want.into()
            }]
        );
        assert_eq!(
            run(&mut deps, ROOT, burn_from(NUSD, 1, address)).unwrap(),
            [HostMsg::Burn {
                denom: NUSD.into(),
                amount: 1u32.into(),
                from: want.into()
            }]
        );
    }
    for msg in [mint(NUSD, 0, None), burn_from(NUSD, 0, None)] {
        assert_eq!(run(&mut deps, ROOT, msg), Err(ContractError::ZeroAmount));
    }
    for msg in [mint("unibi", 1, None), burn_from("unibi", 1, None)] {
        assert_eq!(
            run(&mut deps, ROOT, msg),
            Err(ContractError::DenomNotFound("unibi".into()))
        );
    }
}

#[test]
fn burn_native_only_spends_from_the_sender() {
    let mut deps = setup(vec![]);
    let burn = |amount: u32| ExecuteMsg::BurnNative {
        denom: "unibi".into(),
        amount: amount.into(),
    };
    assert_eq!(
        run(&mut deps, "holder", burn(123)).unwrap(),
        [HostMsg::Burn {
            denom: "unibi".into(),
            amount: 123u32.into(),
            from: "holder".into()
        }]
    );
    assert_eq!(
        run(&mut deps, "holder", burn(0)),
        Err(ContractError::ZeroAmount)
    );
}

#[test]
fn metadata_edits_check_the_admin_or_sudo() {
    let mut deps = setup(vec![record(NUSD, "admin")]);
    // The SDK omits empty fields from its JSON.
    let metadata: Metadata = from_json(
        br#"{"denom_units":[{"denom":"ibc/F0"},{"denom":"USDC","exponent":6}],
            "base":"ibc/F0","display":"USDC","name":"USDC","symbol":"USDC"}"#,
    )
    .unwrap();
    let sudo = ExecuteMsg::SudoSetDenomMetadata {
        metadata: metadata.clone(),
    };
    for sender in [ROOT, OPER] {
        assert_eq!(
            run(&mut deps, sender, sudo.clone()).unwrap(),
            [HostMsg::SetDenomMetadata {
                metadata: metadata.clone()
            }]
        );
    }
    // Governance can create denoms but holds no sudo role.
    for sender in [GOV, "admin"] {
        assert_eq!(
            run(&mut deps, sender, sudo.clone()),
            Err(ContractError::NotSudo(sender.into()))
        );
    }
    assert_eq!(
        run(&mut deps, "admin", ExecuteMsg::SetDenomMetadata { metadata }),
        Err(ContractError::DenomNotFound("ibc/F0".into()))
    );
}

#[test]
fn only_governance_updates_params() {
    let mut deps = setup(vec![]);
    let update = |gas| ExecuteMsg::UpdateParams {
        params: params(gas),
    };
    assert!(matches!(
        run(&mut deps, ROOT, update(1)),
        Err(ContractError::NotAuthority { .. })
    ));
    assert_eq!(
        run(&mut deps, GOV, update(0)),
        Err(ContractError::InvalidParams)
    );
    run(&mut deps, GOV, update(69_420)).unwrap();
    assert_eq!(ask::<Params>(&deps, QueryMsg::Params {}), params(69_420));
}

#[test]
fn denoms_lists_exactly_one_creator() {
    let deps = setup(vec![
        record("tf/a/zeta", "x"),
        record("tf/a/alpha", ""),
        record("tf/ab/other", "x"),
        record("tf/a0/other", "x"),
    ]);
    let denoms = |creator: &str| {
        ask::<Vec<String>>(
            &deps,
            QueryMsg::Denoms {
                creator: creator.into(),
            },
        )
    };
    assert_eq!(denoms("a"), ["tf/a/alpha", "tf/a/zeta"]);
    assert_eq!(denoms("ab"), ["tf/ab/other"]);
    assert!(denoms("none").is_empty());
}

#[test]
fn nobody_controls_an_abandoned_denom() {
    let mut deps = setup(vec![record(NUSD, "")]);
    assert!(matches!(
        run(&mut deps, ROOT, mint(NUSD, 1, None)),
        Err(ContractError::NotAdmin { .. })
    ));
}

/// The host writes and reads these exact bytes.
#[test]
fn storage_layout_is_stable() {
    let deps = setup(vec![record(NUSD, ROOT)]);
    for (key, value) in [
        (b"authority".to_vec(), r#""gov""#),
        (
            b"params".to_vec(),
            r#"{"denom_creation_gas_consume":"4000000"}"#,
        ),
        ([b"\x00\x06admins", NUSD.as_bytes()].concat(), r#""root""#),
    ] {
        assert_eq!(deps.storage.get(&key), Some(value.as_bytes().to_vec()));
    }
}

#[test]
fn attached_funds_are_rejected() {
    let mut deps = setup(vec![]);
    let info = mock_info(ROOT, &coins(1, "unibi"));
    assert_eq!(
        execute(deps.as_mut(), mock_env(), info, create("nusd")),
        Err(ContractError::FundsNotAllowed)
    );
}
