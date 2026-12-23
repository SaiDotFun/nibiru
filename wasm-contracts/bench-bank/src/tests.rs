use super::*;
use nibiru_std::cw::{
    coin, from_json,
    testing::{mock_dependencies, mock_env, mock_info},
};

fn balance_of(deps: Deps, address: &str, denom: &str) -> u128 {
    let msg = QueryMsg::Balance { address: address.into(), denom: denom.into() };
    let resp: Coin = from_json(query(deps, mock_env(), msg).unwrap()).unwrap();
    resp.amount.u128()
}

#[test]
fn genesis_and_host_moves_change_balances() {
    let mut deps = mock_dependencies();
    let genesis = Genesis {
        balances: vec![Balance { address: "alice".into(), coins: vec![coin(100, "uusdc")] }],
    };
    instantiate(deps.as_mut(), mock_env(), mock_info("owner", &[]), InstantiateMsg { genesis })
        .unwrap();

    let send = SudoMsg::Send { from: "alice".into(), to: "bob".into(), amount: vec![coin(30, "uusdc")] };
    sudo(deps.as_mut(), mock_env(), send).unwrap();
    let attach = SudoMsg::AttachFunds {
        from: "alice".into(),
        contract: "perp".into(),
        amount: vec![coin(20, "uusdc")],
    };
    sudo(deps.as_mut(), mock_env(), attach).unwrap();
    let fee = SudoMsg::PayFee { payer: "bob".into(), amount: vec![coin(30, "uusdc")] };
    sudo(deps.as_mut(), mock_env(), fee).unwrap();

    assert_eq!(balance_of(deps.as_ref(), "alice", "uusdc"), 50);
    assert_eq!(balance_of(deps.as_ref(), "perp", "uusdc"), 20);
    assert_eq!(balance_of(deps.as_ref(), "bob", "uusdc"), 0);
    // An emptied balance leaves no record behind.
    assert!(deps.storage.get(&balance_key("bob", "uusdc")).is_none());
    assert_eq!(balance_of(deps.as_ref(), FEE_COLLECTOR, "uusdc"), 30);
}

#[test]
fn overdraft_is_refused() {
    let mut deps = mock_dependencies();
    let send = SudoMsg::Transfer { from: "alice".into(), to: "bob".into(), amount: vec![coin(1, "uusdc")] };
    let err = sudo(deps.as_mut(), mock_env(), send).unwrap_err();
    assert!(err.to_string().contains("insufficient uusdc"), "{err}");
}

#[test]
fn trade_pays_out_and_settles_with_funds() {
    let mut deps = mock_dependencies();
    let env = mock_env();
    deps.querier.update_balance(env.contract.address.as_str(), vec![coin(10, "uusdc")]);
    let trade = |settle| ExecuteMsg::Trade {
        payout_to: "trader".into(),
        payout: coin(6, "uusdc"),
        vault: "vault".into(),
        settle: coin(settle, "uusdc"),
    };
    let err = execute(deps.as_mut(), env.clone(), mock_info("trader", &[]), trade(5)).unwrap_err();
    assert!(err.to_string().contains("underfunded"), "{err}");

    let resp = execute(deps.as_mut(), env, mock_info("trader", &[]), trade(4)).unwrap();
    assert!(matches!(resp.messages[0].msg, CosmosMsg::Bank(BankMsg::Send { .. })));
    assert!(matches!(
        &resp.messages[1].msg,
        CosmosMsg::Wasm(WasmMsg::Execute { funds, .. }) if funds == &vec![coin(4, "uusdc")]
    ));
}
