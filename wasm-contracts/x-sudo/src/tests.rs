use bech32::{ToBase32, Variant};
use cosmwasm_std::testing::{mock_dependencies, mock_env, mock_info};
use cosmwasm_std::{from_json, Storage};

use crate::contract::{
    execute, instantiate, query, ContractError, CHAIN_PARAMS,
};
use crate::msg::{
    ExecuteMsg, InstantiateMsg, QueryMsg, RoleMembers, Sudoers, ZeroGasActors,
};
use crate::state::{SUDOERS, WASM_BLOCK_HOOKS_CONTRACT, ZERO_GAS_ACTORS};

fn addr(byte: u8, len: usize) -> String {
    bech32::encode("nibi", vec![byte; len].to_base32(), Variant::Bech32).unwrap()
}

fn init(
    storage: cosmwasm_std::DepsMut,
    root: String,
    roles: Vec<RoleMembers>,
    actors: Option<ZeroGasActors>,
    hook: String,
) -> Result<(), ContractError> {
    instantiate(
        storage,
        mock_env(),
        mock_info("uploader", &[]),
        InstantiateMsg {
            sudoers: Sudoers { root, roles },
            zero_gas_actors: actors,
            wasm_block_hooks_contract: hook,
        },
    )?;
    Ok(())
}

#[test]
fn role_aliases_normalize_and_conflicting_edits_do_not_write() {
    let mut deps = mock_dependencies();
    let root = addr(1, 20);
    let member = addr(2, 20);
    let uppercase = member.to_ascii_uppercase();
    let eth = format!("0x{}", hex::encode([2; 20]));
    let cw = addr(3, 32);
    let wasm_deployer = "wasm_deployer".to_string();
    init(deps.as_mut(), root.clone(), vec![], None, String::new()).unwrap();

    execute(
        deps.as_mut(),
        mock_env(),
        mock_info(&root, &[]),
        ExecuteMsg::UpdateRoleMembers {
            role: wasm_deployer.clone(),
            add: vec![
                eth.clone(),
                uppercase.clone(),
                cw.clone(),
                member.clone(),
            ],
            remove: vec![],
        },
    )
    .unwrap();
    let state = SUDOERS.load(deps.as_ref().storage).unwrap();
    let mut expected_members = vec![member.clone(), cw.clone()];
    expected_members.sort();
    assert_eq!(state.roles[0].members, expected_members);
    let can_deploy: bool = from_json(
        query(
            deps.as_ref(),
            mock_env(),
            QueryMsg::HasPermission {
                actor: uppercase.clone(),
                role: wasm_deployer.clone(),
            },
        )
        .unwrap(),
    )
    .unwrap();
    assert!(can_deploy);

    assert_eq!(
        execute(
            deps.as_mut(),
            mock_env(),
            mock_info(&root, &[]),
            ExecuteMsg::UpdateRoleMembers {
                role: wasm_deployer.clone(),
                add: vec![uppercase.clone()],
                remove: vec![eth.clone()],
            },
        )
        .unwrap_err(),
        ContractError::ConflictingRoleEdit(member.clone())
    );
    assert_eq!(SUDOERS.load(deps.as_ref().storage).unwrap(), state);
    assert_eq!(
        execute(
            deps.as_mut(),
            mock_env(),
            mock_info(&member, &[]),
            ExecuteMsg::UpdateRoleMembers {
                role: wasm_deployer.clone(),
                add: vec![],
                remove: vec![uppercase],
            },
        )
        .unwrap_err(),
        ContractError::Unauthorized
    );

    execute(
        deps.as_mut(),
        mock_env(),
        mock_info(&root, &[]),
        ExecuteMsg::UpdateRoleMembers {
            role: wasm_deployer,
            add: vec![],
            remove: vec![eth, cw],
        },
    )
    .unwrap();
    assert!(SUDOERS
        .load(deps.as_ref().storage)
        .unwrap()
        .roles
        .is_empty());
}

#[test]
fn root_rotation_and_hook_registry_keep_native_identity_rules() {
    let mut deps = mock_dependencies();
    let root = addr(1, 20);
    let next_root = addr(2, 32);
    let uppercase_root = root.to_ascii_uppercase();
    let hook = addr(3, 32);
    init(deps.as_mut(), uppercase_root, vec![], None, hook.clone()).unwrap();

    assert_eq!(
        execute(
            deps.as_mut(),
            mock_env(),
            mock_info(&root, &[]),
            ExecuteMsg::UpdateRoleMembers {
                role: CHAIN_PARAMS.to_string(),
                add: vec![next_root.clone()],
                remove: vec![],
            },
        )
        .unwrap_err(),
        ContractError::Unauthorized
    );
    execute(
        deps.as_mut(),
        mock_env(),
        mock_info(&root, &[]),
        ExecuteMsg::ChangeRoot {
            new_root: next_root.clone(),
        },
    )
    .unwrap();
    let clear = ExecuteMsg::EditWasmBlockHooksContract {
        contract: String::new(),
    };
    assert_eq!(
        execute(
            deps.as_mut(),
            mock_env(),
            mock_info(&root, &[]),
            clear.clone(),
        )
        .unwrap_err(),
        ContractError::Unauthorized
    );
    assert!(execute(
        deps.as_mut(),
        mock_env(),
        mock_info(&next_root, &[]),
        ExecuteMsg::EditWasmBlockHooksContract { contract: root },
    )
    .is_err());
    assert_eq!(
        WASM_BLOCK_HOOKS_CONTRACT
            .load(deps.as_ref().storage)
            .unwrap(),
        hook
    );
    execute(deps.as_mut(), mock_env(), mock_info(&next_root, &[]), clear)
        .unwrap();
    assert_eq!(
        WASM_BLOCK_HOOKS_CONTRACT
            .load(deps.as_ref().storage)
            .unwrap(),
        ""
    );
}

#[test]
fn zero_gas_state_uses_exact_text_dedup_and_a_stable_raw_key() {
    let mut deps = mock_dependencies();
    let root = addr(1, 20);
    let editor = addr(2, 20);
    let hook = addr(3, 32);
    let evm = format!("0x{}", hex::encode([0xAB; 20]));
    let uppercase_evm = evm.to_ascii_uppercase();
    init(
        deps.as_mut(),
        root,
        vec![RoleMembers {
            role: CHAIN_PARAMS.to_string(),
            members: vec![editor.clone()],
        }],
        None,
        String::new(),
    )
    .unwrap();

    let actors = ZeroGasActors {
        senders: vec![editor.clone(), editor.clone()],
        contracts: vec![hook.clone(), hook.clone()],
        always_zero_gas_contracts: vec![
            evm.clone(),
            uppercase_evm.clone(),
            evm.clone(),
        ],
    };
    assert_eq!(
        execute(
            deps.as_mut(),
            mock_env(),
            mock_info(&hook, &[]),
            ExecuteMsg::EditZeroGasActors {
                actors: actors.clone(),
            },
        )
        .unwrap_err(),
        ContractError::Unauthorized
    );
    execute(
        deps.as_mut(),
        mock_env(),
        mock_info(&editor, &[]),
        ExecuteMsg::EditZeroGasActors { actors },
    )
    .unwrap();

    let state = ZERO_GAS_ACTORS.load(deps.as_ref().storage).unwrap();
    assert_eq!(state.senders, vec![editor.clone()]);
    assert_eq!(state.contracts, vec![hook.clone()]);
    assert_eq!(state.always_zero_gas_contracts, vec![evm, uppercase_evm]);
    let raw: ZeroGasActors =
        from_json(deps.storage.get(b"zero_gas_actors").unwrap()).unwrap();
    assert_eq!(raw, state);

    assert!(execute(
        deps.as_mut(),
        mock_env(),
        mock_info(&editor, &[]),
        ExecuteMsg::EditZeroGasActors {
            actors: ZeroGasActors {
                always_zero_gas_contracts: vec![hook],
                ..ZeroGasActors::default()
            },
        },
    )
    .is_err());
    assert_eq!(ZERO_GAS_ACTORS.load(deps.as_ref().storage).unwrap(), state);
}

#[test]
fn genesis_validates_duplicate_roles_before_writing() {
    let mut deps = mock_dependencies();
    let role = RoleMembers {
        role: CHAIN_PARAMS.to_string(),
        members: vec![addr(2, 20)],
    };
    assert_eq!(
        init(
            deps.as_mut(),
            addr(1, 20),
            vec![role.clone(), role],
            None,
            String::new(),
        )
        .unwrap_err(),
        ContractError::DuplicateRole(CHAIN_PARAMS.into())
    );
    assert!(deps.storage.get(b"sudoers").is_none());
}
