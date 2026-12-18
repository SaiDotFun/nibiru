use nibiru_std::cw_schema::cw_serde;
#[cfg(not(feature = "library"))]
use nibiru_std::cw::entry_point;
use nibiru_std::cw::{
    DepsMut, Env, Order, Response, StdError, StdResult, Uint128, Uint64,
};
use nibiru_std::cw_state::{Item, Map};

use crate::{
    msg::{NativeDenom, VestingSchedule},
    state::{
        VestingAccount, Whitelist, DENOM, UNALLOCATED_AMOUNT, VESTING_ACCOUNTS,
        WHITELIST,
    },
};

#[cw_serde]
pub enum MigrateMsg {
    V1 {
        source_code_id: u64,
        denom: String,
        admin: String,
        managers: Vec<String>,
    },
    V2 {
        source_code_id: u64,
    },
}

// Deserialize the deployed V1 storage without linking its Wasm entry points.
#[cw_serde]
struct V1Account {
    master_address: Option<String>,
    address: String,
    vesting_denom: NativeDenom,
    vesting_amount: Uint128,
    vesting_schedule: V1Schedule,
    claimed_amount: Uint128,
}

#[cw_serde]
pub(crate) enum V1Schedule {
    LinearVesting {
        start_time: Uint64,
        end_time: Uint64,
        vesting_amount: Uint128,
    },
    LinearVestingWithCliff {
        start_time: Uint64,
        end_time: Uint64,
        vesting_amount: Uint128,
        cliff_amount: Uint128,
        cliff_time: Uint64,
    },
}

const V1_ACCOUNTS: Map<(&str, &str), V1Account> = Map::new("vesting_accounts");

const MIGRATION_APPLIED: Item<bool> = Item::new("vesting_migration_applied");
pub(crate) const V1_MIGRATED: Item<bool> = Item::new("vesting_migrated_from_v1");
pub(crate) const LEGACY_SCHEDULES: Map<&str, V1Schedule> =
    Map::new("legacy_v1_schedules");

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn migrate(
    mut deps: DepsMut,
    env: Env,
    msg: MigrateMsg,
) -> StdResult<Response> {
    if MIGRATION_APPLIED.exists(deps.storage) {
        return Err(StdError::generic_err("vesting migration already applied"));
    }

    let expected_code = match &msg {
        MigrateMsg::V1 { source_code_id, .. }
        | MigrateMsg::V2 { source_code_id } => *source_code_id,
    };
    // The keeper updates the instance's code ID after this entry point succeeds.
    let current = deps
        .querier
        .query_wasm_contract_info(&env.contract.address)?;
    if current.code_id != expected_code {
        return Err(StdError::generic_err("unexpected source code ID"));
    }

    let source = match msg {
        MigrateMsg::V2 { .. } => {
            DENOM.load(deps.storage)?;
            UNALLOCATED_AMOUNT.load(deps.storage)?;
            WHITELIST.load(deps.storage)?;
            for account in VESTING_ACCOUNTS.range(
                deps.storage,
                None,
                None,
                Order::Ascending,
            ) {
                account?;
            }
            "v2"
        }
        MigrateMsg::V1 {
            denom,
            admin,
            managers,
            ..
        } => {
            migrate_v1(deps.branch(), &env, denom, admin, managers)?;
            V1_MIGRATED.save(deps.storage, &true)?;
            "v1"
        }
    };
    MIGRATION_APPLIED.save(deps.storage, &true)?;
    Ok(Response::new().add_attribute("vesting_source", source))
}

fn migrate_v1(
    deps: DepsMut,
    env: &Env,
    denom: String,
    admin: String,
    managers: Vec<String>,
) -> StdResult<()> {
    if DENOM.exists(deps.storage)
        || UNALLOCATED_AMOUNT.exists(deps.storage)
        || WHITELIST.exists(deps.storage)
    {
        return Err(StdError::generic_err("V2 state already exists"));
    }
    deps.api.addr_validate(&admin)?;
    for manager in &managers {
        deps.api.addr_validate(manager)?;
    }
    let mut outstanding = Uint128::zero();
    let mut converted = Vec::new();
    let native = NativeDenom::Native(denom.clone());
    let denom_key = format!("native-{denom}");

    for row in V1_ACCOUNTS.range(deps.storage, None, None, Order::Ascending) {
        let ((address, key), account) = row?;
        if key != denom_key || account.vesting_denom != native {
            return Err(StdError::generic_err(
                "V1 position is not in the selected native denomination",
            ));
        }
        if account.master_address.is_some() {
            return Err(StdError::generic_err(
                "V1 position has a deregistration authority",
            ));
        }
        if account.address != address {
            return Err(StdError::generic_err(
                "V1 beneficiary key does not match the account",
            ));
        }
        deps.api.addr_validate(&address)?;
        let (start_time, end_time, cliff_time, vesting_amount, cliff_amount) =
            match &account.vesting_schedule {
                V1Schedule::LinearVesting {
                    start_time,
                    end_time,
                    vesting_amount,
                } => (
                    *start_time,
                    *end_time,
                    *start_time,
                    *vesting_amount,
                    Uint128::zero(),
                ),
                V1Schedule::LinearVestingWithCliff {
                    start_time,
                    end_time,
                    cliff_time,
                    vesting_amount,
                    cliff_amount,
                } => (
                    *start_time,
                    *end_time,
                    *cliff_time,
                    *vesting_amount,
                    *cliff_amount,
                ),
            };
        // V1 accepted a cliff outside the start/end interval, and the V2
        // calculation preserves its original payout at each second.
        if end_time <= start_time
            || vesting_amount.is_zero()
            || vesting_amount != account.vesting_amount
            || cliff_amount > vesting_amount
        {
            return Err(StdError::generic_err(
                "invalid V1 vesting schedule or claimed amount",
            ));
        }
        let new_account = VestingAccount {
            address,
            vesting_amount,
            cliff_amount,
            vesting_schedule: VestingSchedule::LinearVestingWithCliff {
                start_time,
                end_time,
                cliff_time,
            },
            claimed_amount: account.claimed_amount,
        };
        if new_account.claimed_amount
            > new_account.vested_amount(env.block.time)?
        {
            return Err(StdError::generic_err(
                "V1 claimed amount exceeds vested amount",
            ));
        }
        outstanding = outstanding.checked_add(
            vesting_amount.checked_sub(new_account.claimed_amount)?,
        )?;
        converted.push((new_account, account.vesting_schedule));
    }

    let balance = deps.querier.query_balance(&env.contract.address, &denom)?;
    if balance.amount < outstanding {
        return Err(StdError::generic_err(
            "V1 balance does not cover outstanding vesting",
        ));
    }

    for (account, original_schedule) in converted {
        let address = &account.address;
        V1_ACCOUNTS.remove(deps.storage, (address, &denom_key));
        VESTING_ACCOUNTS.save(deps.storage, address, &account)?;
        LEGACY_SCHEDULES.save(deps.storage, address, &original_schedule)?;
    }
    DENOM.save(deps.storage, &denom)?;
    // A V1 balance did not give an operator withdrawal authority.
    UNALLOCATED_AMOUNT.save(deps.storage, &Uint128::zero())?;
    WHITELIST.save(
        deps.storage,
        &Whitelist {
            admin,
            members: managers.into_iter().collect(),
        },
    )?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        contract::{execute, instantiate, query},
        msg::{
            ExecuteMsg, InstantiateMsg, QueryMsg, VestingAccountResponse,
            VestingScheduleQueryOutput,
        },
    };
    use nibiru_std::cw::{
        attr, coin, from_json,
        testing::{mock_dependencies, mock_env, mock_info, MockQuerier},
        to_json_binary, BankMsg, ContractInfoResponse, ContractResult,
        CosmosMsg, SystemResult, Timestamp,
    };

    fn mock_source_code(querier: &mut MockQuerier, code_id: u64) {
        querier.update_wasm(move |_| {
            let mut response = ContractInfoResponse::default();
            response.code_id = code_id;
            SystemResult::Ok(ContractResult::Ok(
                to_json_binary(&response).unwrap(),
            ))
        });
    }

    fn legacy_account() -> V1Account {
        V1Account {
            master_address: None,
            address: "beneficiary".into(),
            vesting_denom: NativeDenom::Native("unibi".into()),
            vesting_amount: Uint128::new(100),
            vesting_schedule: V1Schedule::LinearVesting {
                start_time: Uint64::new(100),
                end_time: Uint64::new(200),
                vesting_amount: Uint128::new(100),
            },
            claimed_amount: Uint128::new(20),
        }
    }

    fn v1_msg() -> MigrateMsg {
        MigrateMsg::V1 {
            source_code_id: 19,
            denom: "unibi".into(),
            admin: "campaign-admin".into(),
            managers: vec![],
        }
    }

    #[test]
    fn v1_migration_keeps_query_shape_and_pays_duplicate_denoms_once(
    ) -> StdResult<()> {
        let mut deps = mock_dependencies();
        mock_source_code(&mut deps.querier, 19);
        let mut env = mock_env();
        env.block.time = Timestamp::from_seconds(150);
        deps.querier.update_balance(
            env.contract.address.clone(),
            vec![coin(90, "unibi")],
        );
        V1_ACCOUNTS.save(
            deps.as_mut().storage,
            ("beneficiary", "native-unibi"),
            &legacy_account(),
        )?;

        migrate(deps.as_mut(), env.clone(), v1_msg())?;
        let response: VestingAccountResponse = from_json(query(
            deps.as_ref(),
            env.clone(),
            QueryMsg::VestingAccount {
                address: "beneficiary".into(),
                start_after: None,
                limit: None,
            },
        )?)?;
        let cw20_cursor = from_json(
            br#"{"vesting_account":{"address":"beneficiary","start_after":{"cw20":"token0001"}}}"#,
        )?;
        assert_eq!(
            from_json::<VestingAccountResponse>(query(
                deps.as_ref(),
                env.clone(),
                cw20_cursor
            )?)?,
            response,
        );
        let native_cursor = from_json(
            br#"{"vesting_account":{"address":"beneficiary","start_after":{"native":"unibi"}}}"#,
        )?;
        assert!(from_json::<VestingAccountResponse>(query(
            deps.as_ref(),
            env.clone(),
            native_cursor
        )?)?
        .vestings
        .is_empty());
        assert_eq!(response.vestings[0].claimable_amount, Uint128::new(30));
        assert_eq!(response.vestings[0].master_address, None);
        assert_eq!(
            response.vestings[0].vesting_schedule,
            VestingScheduleQueryOutput::LinearVesting {
                start_time: Uint64::new(100),
                end_time: Uint64::new(200),
                vesting_amount: Uint128::new(100),
            }
        );
        assert_eq!(
            UNALLOCATED_AMOUNT.load(deps.as_ref().storage)?,
            Uint128::zero()
        );

        let deregister = execute(
            deps.as_mut(),
            env.clone(),
            mock_info("campaign-admin", &[]),
            ExecuteMsg::DeregisterVestingAccounts {
                addresses: vec!["beneficiary".into()],
            },
        )
        .unwrap();
        assert!(deregister.messages.is_empty());
        assert!(deregister.events.is_empty());
        assert!(VESTING_ACCOUNTS.has(deps.as_ref().storage, "beneficiary"));

        let msg: ExecuteMsg = from_json(
            br#"{"claim":{"denoms":[{"native":"unibi"},{"native":"unibi"}],"recipient":"payout-wallet"}}"#,
        )?;
        let claim = execute(
            deps.as_mut(),
            env.clone(),
            mock_info("beneficiary", &[]),
            msg.clone(),
        )
        .unwrap();
        assert_eq!(claim.messages.len(), 1);
        assert_eq!(
            claim.messages[0].msg,
            CosmosMsg::Bank(BankMsg::Send {
                to_address: "payout-wallet".into(),
                amount: vec![coin(30, "unibi")],
            })
        );
        assert_eq!(
            claim.attributes[2],
            attr("vesting_denom", r#"{"native":"unibi"}"#),
        );
        let no_op =
            execute(deps.as_mut(), env, mock_info("beneficiary", &[]), msg)
                .unwrap();
        assert!(no_op.messages.is_empty());
        assert_eq!(
            no_op.attributes,
            [attr("action", "claim"), attr("address", "beneficiary")],
        );
        Ok(())
    }

    #[test]
    fn v1_empty_claim_still_succeeds_after_full_payout() -> StdResult<()> {
        let mut deps = mock_dependencies();
        mock_source_code(&mut deps.querier, 19);
        let mut env = mock_env();
        env.block.time = Timestamp::from_seconds(200);
        deps.querier.update_balance(
            env.contract.address.clone(),
            vec![coin(80, "unibi")],
        );
        V1_ACCOUNTS.save(
            deps.as_mut().storage,
            ("beneficiary", "native-unibi"),
            &legacy_account(),
        )?;
        migrate(deps.as_mut(), env.clone(), v1_msg())?;

        let claim = execute(
            deps.as_mut(),
            env.clone(),
            mock_info("beneficiary", &[]),
            from_json(br#"{"claim":{"denoms":[{"native":"unibi"}]}}"#)?,
        )
        .unwrap();
        assert_eq!(
            claim.messages[0].msg,
            CosmosMsg::Bank(BankMsg::Send {
                to_address: "beneficiary".into(),
                amount: vec![coin(80, "unibi")],
            }),
        );
        assert!(!VESTING_ACCOUNTS.has(deps.as_ref().storage, "beneficiary"));
        assert!(!LEGACY_SCHEDULES.has(deps.as_ref().storage, "beneficiary"));

        let no_op = execute(
            deps.as_mut(),
            env,
            mock_info("beneficiary", &[]),
            from_json(
                br#"{"claim":{"denoms":[],"recipient":"payout-wallet"}}"#,
            )?,
        )
        .unwrap();
        assert!(no_op.messages.is_empty());
        assert_eq!(
            no_op.attributes,
            [attr("action", "claim"), attr("address", "beneficiary")],
        );
        Ok(())
    }

    #[test]
    fn v1_claim_preserves_uppercase_bank_recipient() -> StdResult<()> {
        let mut deps = mock_dependencies();
        mock_source_code(&mut deps.querier, 19);
        let mut env = mock_env();
        env.block.time = Timestamp::from_seconds(150);
        deps.querier.update_balance(
            env.contract.address.clone(),
            vec![coin(90, "unibi")],
        );
        V1_ACCOUNTS.save(
            deps.as_mut().storage,
            ("beneficiary", "native-unibi"),
            &legacy_account(),
        )?;
        migrate(deps.as_mut(), env.clone(), v1_msg())?;

        let payout = "NIBI1372PYZ4CCTZ4NS434GDT82QC46A0EH48JQPRR7";
        let msg = from_json(format!(
            r#"{{"claim":{{"denoms":[{{"native":"unibi"}}],"recipient":"{payout}"}}}}"#
        ))?;
        let claim =
            execute(deps.as_mut(), env, mock_info("beneficiary", &[]), msg)
                .unwrap();
        assert_eq!(claim.messages.len(), 1);
        assert_eq!(
            claim.messages[0].msg,
            CosmosMsg::Bank(BankMsg::Send {
                to_address: payout.into(),
                amount: vec![coin(30, "unibi")],
            }),
        );
        Ok(())
    }

    #[test]
    fn migration_rejects_wrong_layout_and_revocable_v1_before_writing(
    ) -> StdResult<()> {
        let mut deps = mock_dependencies();
        mock_source_code(&mut deps.querier, 19);
        let env = mock_env();
        let mut account = legacy_account();
        account.master_address = Some("master".into());
        V1_ACCOUNTS.save(
            deps.as_mut().storage,
            ("beneficiary", "native-unibi"),
            &account,
        )?;
        assert!(migrate(
            deps.as_mut(),
            env.clone(),
            MigrateMsg::V2 { source_code_id: 19 }
        )
        .is_err());
        assert!(migrate(deps.as_mut(), env, v1_msg()).is_err());
        assert!(!DENOM.exists(deps.as_ref().storage));
        assert!(V1_ACCOUNTS
            .has(deps.as_ref().storage, ("beneficiary", "native-unibi")));
        Ok(())
    }

    #[test]
    fn v2_rehearsal_keeps_campaign_state_and_rejects_replay() {
        let mut deps = mock_dependencies();
        mock_source_code(&mut deps.querier, 19);
        let env = mock_env();
        instantiate(
            deps.as_mut(),
            env.clone(),
            mock_info("creator", &[coin(300, "unibi")]),
            InstantiateMsg {
                admin: "campaign-admin".into(),
                managers: vec!["campaign-manager".into()],
            },
        )
        .unwrap();
        assert!(migrate(deps.as_mut(), env.clone(), v1_msg()).is_err());
        let before = WHITELIST.load(deps.as_ref().storage).unwrap();
        let error = migrate(
            deps.as_mut(),
            env.clone(),
            MigrateMsg::V2 { source_code_id: 36 },
        )
        .unwrap_err();
        assert!(error.to_string().contains("unexpected source code ID"));
        migrate(
            deps.as_mut(),
            env.clone(),
            MigrateMsg::V2 { source_code_id: 19 },
        )
        .unwrap();
        assert_eq!(WHITELIST.load(deps.as_ref().storage).unwrap(), before);
        assert_eq!(
            UNALLOCATED_AMOUNT.load(deps.as_ref().storage).unwrap(),
            Uint128::new(300)
        );
        let error = execute(
            deps.as_mut(),
            env.clone(),
            mock_info("beneficiary", &[]),
            from_json(br#"{"claim":{"denoms":[]}}"#).unwrap(),
        )
        .unwrap_err();
        assert!(error
            .to_string()
            .contains("legacy claim arguments require a migrated V1 position"));
        assert!(migrate(
            deps.as_mut(),
            env,
            MigrateMsg::V2 { source_code_id: 19 }
        )
        .is_err());
    }

    #[test]
    fn v1_requires_all_outstanding_claims_to_be_funded() -> StdResult<()> {
        let mut deps = mock_dependencies();
        mock_source_code(&mut deps.querier, 19);
        let mut env = mock_env();
        env.block.time = Timestamp::from_seconds(150);
        deps.querier.update_balance(
            env.contract.address.clone(),
            vec![coin(79, "unibi")],
        );
        V1_ACCOUNTS.save(
            deps.as_mut().storage,
            ("beneficiary", "native-unibi"),
            &legacy_account(),
        )?;
        let err = migrate(deps.as_mut(), env, v1_msg()).unwrap_err();
        assert!(err
            .to_string()
            .contains("does not cover outstanding vesting"));
        assert!(!DENOM.exists(deps.as_ref().storage));
        assert!(V1_ACCOUNTS
            .has(deps.as_ref().storage, ("beneficiary", "native-unibi")));
        Ok(())
    }

    #[test]
    fn cw20_messages_and_legacy_positions_are_rejected() -> StdResult<()> {
        assert!(from_json::<ExecuteMsg>(
            br#"{"claim":{"denoms":[{"cw20":"token-contract"}]}}"#,
        )
        .is_err());

        let mut deps = mock_dependencies();
        mock_source_code(&mut deps.querier, 19);
        let mut row = serde_json::to_value(legacy_account()).unwrap();
        row["vesting_denom"] = serde_json::json!({"cw20": "token-contract"});
        let key = V1_ACCOUNTS.key(("beneficiary", "cw20-token-contract"));
        deps.as_mut()
            .storage
            .set(&key, to_json_binary(&row)?.as_slice());

        assert!(migrate(deps.as_mut(), mock_env(), v1_msg()).is_err());
        assert!(deps.as_ref().storage.get(&key).is_some());
        assert!(!DENOM.exists(deps.as_ref().storage));
        assert!(!MIGRATION_APPLIED.exists(deps.as_ref().storage));
        Ok(())
    }

    #[test]
    fn v1_migration_preserves_a_cliff_at_the_end_time() -> StdResult<()> {
        let mut deps = mock_dependencies();
        mock_source_code(&mut deps.querier, 19);
        let mut env = mock_env();
        env.block.time = Timestamp::from_seconds(199);
        deps.querier.update_balance(
            env.contract.address.clone(),
            vec![coin(100, "unibi")],
        );
        let mut account = legacy_account();
        account.claimed_amount = Uint128::zero();
        account.vesting_schedule = V1Schedule::LinearVestingWithCliff {
            start_time: Uint64::new(100),
            end_time: Uint64::new(200),
            cliff_time: Uint64::new(200),
            vesting_amount: Uint128::new(100),
            cliff_amount: Uint128::new(20),
        };
        V1_ACCOUNTS.save(
            deps.as_mut().storage,
            ("beneficiary", "native-unibi"),
            &account,
        )?;

        migrate(deps.as_mut(), env, v1_msg())?;
        let account =
            VESTING_ACCOUNTS.load(deps.as_ref().storage, "beneficiary")?;
        for (seconds, amount) in [(199, 0), (200, 20), (201, 100)] {
            assert_eq!(
                account.vested_amount(Timestamp::from_seconds(seconds))?,
                Uint128::new(amount),
            );
        }
        Ok(())
    }
}
