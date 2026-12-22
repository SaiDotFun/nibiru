use bech32::{ToBase32, Variant};
use nibiru_std::cw::testing::{mock_dependencies, mock_env, mock_info};
use nibiru_std::cw::{from_json, Storage};

use crate::contract::{
    execute as execute_contract, instantiate, query, ContractError, CHAIN_PARAMS,
};
use crate::msg::{
    Action, ExecuteMsg, InstantiateMsg, QueryMsg, RoleMembers, Sudoers,
    ZeroGasActors,
};
use crate::state::{
    ADAPTER, SUDOERS, WASM_BLOCK_HOOKS_CONTRACT, ZERO_GAS_ACTORS,
};

fn addr(byte: u8, len: usize) -> String {
    bech32::encode("nibi", vec![byte; len].to_base32(), Variant::Bech32).unwrap()
}

fn adapter() -> String {
    addr(99, 20)
}

fn execute(
    deps: nibiru_std::cw::DepsMut,
    env: nibiru_std::cw::Env,
    original_signer: nibiru_std::cw::MessageInfo,
    action: Action,
) -> Result<nibiru_std::cw::Response, ContractError> {
    execute_contract(
        deps,
        env,
        mock_info(&adapter(), &original_signer.funds),
        ExecuteMsg {
            sender: original_signer.sender.to_string(),
            action,
        },
    )
}

fn init(
    storage: nibiru_std::cw::DepsMut,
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
            adapter: adapter(),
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
        Action::UpdateRoleMembers {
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
            Action::UpdateRoleMembers {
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
            Action::UpdateRoleMembers {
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
        Action::UpdateRoleMembers {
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
    init(
        deps.as_mut(),
        uppercase_root.clone(),
        vec![],
        None,
        hook.clone(),
    )
    .unwrap();

    let edit = Action::EditWasmBlockHooksContract {
        contract: hook.clone(),
    };
    assert_eq!(
        execute(
            deps.as_mut(),
            mock_env(),
            mock_info(&root, &[]),
            edit.clone()
        ),
        Err(ContractError::Unauthorized),
    );
    execute(
        deps.as_mut(),
        mock_env(),
        mock_info(&uppercase_root, &[]),
        edit,
    )
    .unwrap();

    assert_eq!(
        execute(
            deps.as_mut(),
            mock_env(),
            mock_info(&root, &[]),
            Action::UpdateRoleMembers {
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
        Action::ChangeRoot {
            new_root: next_root.clone(),
        },
    )
    .unwrap();
    let clear = Action::EditWasmBlockHooksContract {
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
        Action::EditWasmBlockHooksContract { contract: root },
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
            Action::EditZeroGasActors {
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
        Action::EditZeroGasActors { actors },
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
        Action::EditZeroGasActors {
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

#[test]
fn only_adapter_can_forward_and_forged_senders_do_not_write() {
    let mut deps = mock_dependencies();
    let root = addr(1, 20);
    let stranger = addr(2, 20);
    init(deps.as_mut(), root.clone(), vec![], None, String::new()).unwrap();
    let envelope = ExecuteMsg {
        sender: root.clone(),
        action: Action::ChangeRoot {
            new_root: stranger.clone(),
        },
    };
    for untrusted in [&root, &stranger] {
        assert_eq!(
            execute_contract(
                deps.as_mut(),
                mock_env(),
                mock_info(untrusted, &[]),
                envelope.clone()
            ),
            Err(ContractError::Unauthorized),
        );
    }
    assert_eq!(
        execute_contract(
            deps.as_mut(),
            mock_env(),
            mock_info(&adapter(), &[nibiru_std::cw::coin(1, "unibi")]),
            envelope,
        ),
        Err(ContractError::FundsNotAllowed),
    );
    assert_eq!(SUDOERS.load(deps.as_ref().storage).unwrap().root, root);
    assert_eq!(ADAPTER.load(deps.as_ref().storage).unwrap(), adapter());
}

#[test]
fn rejects_noncanonical_or_wrong_width_adapter() {
    let mut deps = mock_dependencies();
    for bad in [
        adapter().to_ascii_uppercase(),
        addr(99, 32),
        "malformed".into(),
    ] {
        let result = instantiate(
            deps.as_mut(),
            mock_env(),
            mock_info("uploader", &[]),
            InstantiateMsg {
                adapter: bad,
                sudoers: Sudoers {
                    root: addr(1, 20),
                    roles: vec![],
                },
                zero_gas_actors: None,
                wasm_block_hooks_contract: String::new(),
            },
        );
        assert_eq!(result, Err(ContractError::InvalidAdapter));
        assert!(deps.storage.get(b"adapter").is_none());
    }
}
