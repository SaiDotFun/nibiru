use super::*;
use nibiru_std::cw::{
    coin, from_json,
    testing::{mock_dependencies, mock_env, mock_info},
    SubMsg,
};

fn balance_of(deps: Deps, address: &str, denom: &str) -> u128 {
    let msg = QueryMsg::Balance { address: address.into(), denom: denom.into() };
    let resp: BalanceResponse = from_json(query(deps, mock_env(), msg).unwrap()).unwrap();
    resp.amount.amount.u128()
}

#[test]
fn mint_send_and_host_send_move_balances() {
    let mut deps = mock_dependencies();
    let mint = SudoMsg::Mint { to_address: "alice".into(), amount: vec![coin(100, "uusdc")] };
    sudo(deps.as_mut(), mock_env(), mint).unwrap();

    let send = ExecuteMsg::Send { to_address: "bob".into(), amount: vec![coin(30, "uusdc")] };
    execute(deps.as_mut(), mock_env(), mock_info("alice", &[]), send).unwrap();
    assert_eq!(balance_of(deps.as_ref(), "alice", "uusdc"), 70);
    assert_eq!(balance_of(deps.as_ref(), "bob", "uusdc"), 30);

    let host = SudoMsg::Send {
        from_address: "bob".into(),
        to_address: "fees".into(),
        amount: vec![coin(30, "uusdc")],
    };
    sudo(deps.as_mut(), mock_env(), host).unwrap();
    assert_eq!(balance_of(deps.as_ref(), "bob", "uusdc"), 0);
    // An emptied balance leaves no record behind.
    assert!(deps.storage.get(&balance_key("bob", "uusdc")).is_none());
    assert_eq!(balance_of(deps.as_ref(), "fees", "uusdc"), 30);
}

#[test]
fn overdraft_is_refused() {
    let mut deps = mock_dependencies();
    let send = ExecuteMsg::Send { to_address: "bob".into(), amount: vec![coin(1, "uusdc")] };
    let err = execute(deps.as_mut(), mock_env(), mock_info("alice", &[]), send).unwrap_err();
    assert!(err.to_string().contains("insufficient uusdc"), "{err}");
}

#[test]
fn trade_through_a_contract_bank_sends_bank_messages() {
    let mut deps = mock_dependencies();
    let init = InstantiateMsg { bank: Some("bank".into()) };
    instantiate(deps.as_mut(), mock_env(), mock_info("owner", &[]), init).unwrap();
    deps.querier.update_wasm(|query| {
        let WasmQuery::Smart { contract_addr, msg } = query else { panic!("{query:?}") };
        assert_eq!(contract_addr, "bank");
        let QueryMsg::Balance { denom, .. } = from_json(msg).unwrap();
        let resp = BalanceResponse { amount: coin(10, denom) };
        nibiru_std::cw::SystemResult::Ok(nibiru_std::cw::ContractResult::Ok(
            to_json_binary(&resp).unwrap(),
        ))
    });
    let trade = ExecuteMsg::Trade {
        payout_to: "trader".into(),
        payout: coin(6, "uusdc"),
        vault: "vault".into(),
        settle: coin(4, "uusdc"),
    };
    let resp = execute(deps.as_mut(), mock_env(), mock_info("trader", &[]), trade).unwrap();
    let targets: Vec<_> = resp
        .messages
        .iter()
        .map(|SubMsg { msg, .. }| match msg {
            CosmosMsg::Wasm(WasmMsg::Execute { contract_addr, funds, .. }) => {
                assert!(funds.is_empty());
                contract_addr.as_str()
            }
            other => panic!("{other:?}"),
        })
        .collect();
    assert_eq!(targets, ["bank", "bank", "vault"]);
}

#[test]
fn trade_through_x_bank_uses_bank_messages_and_funds() {
    let mut deps = mock_dependencies();
    let env = mock_env();
    deps.querier.update_balance(env.contract.address.as_str(), vec![coin(10, "uusdc")]);
    let trade = ExecuteMsg::Trade {
        payout_to: "trader".into(),
        payout: coin(6, "uusdc"),
        vault: "vault".into(),
        settle: coin(5, "uusdc"),
    };
    let err = execute(deps.as_mut(), env.clone(), mock_info("trader", &[]), trade).unwrap_err();
    assert!(err.to_string().contains("underfunded"), "{err}");

    let trade = ExecuteMsg::Trade {
        payout_to: "trader".into(),
        payout: coin(6, "uusdc"),
        vault: "vault".into(),
        settle: coin(4, "uusdc"),
    };
    let resp = execute(deps.as_mut(), env, mock_info("trader", &[]), trade).unwrap();
    assert!(matches!(resp.messages[0].msg, CosmosMsg::Bank(BankMsg::Send { .. })));
    assert!(matches!(
        &resp.messages[1].msg,
        CosmosMsg::Wasm(WasmMsg::Execute { funds, .. }) if funds == &vec![coin(4, "uusdc")]
    ));
}
