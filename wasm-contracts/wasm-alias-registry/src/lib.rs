use cosmwasm_schema::cw_serde;
use cosmwasm_std::{
    entry_point, to_json_binary, Binary, Deps, DepsMut, Env, HexBinary,
    MessageInfo, Response, StdError, StdResult, Storage,
};

const NAMESPACE: &[u8] = b"sai-wasm/v1/namespace";
const FORWARD: u8 = 1;
const REVERSE: u8 = 2;

#[cw_serde]
pub struct InstantiateMsg {
    pub namespace: HexBinary,
}

#[cw_serde]
pub enum SudoMsg {
    Bind {
        wasm_address: HexBinary,
        alias: HexBinary,
        counter: u64,
    },
}

#[cw_serde]
pub enum QueryMsg {
    Forward { wasm_address: HexBinary },
    Reverse { alias: HexBinary },
}

#[cw_serde]
pub struct Binding {
    pub alias: HexBinary,
    pub counter: u64,
}

#[entry_point]
pub fn instantiate(
    deps: DepsMut,
    _: Env,
    _: MessageInfo,
    msg: InstantiateMsg,
) -> StdResult<Response> {
    let namespace = msg.namespace.as_slice();
    if namespace.len() != 32 || namespace.iter().all(|byte| *byte == 0) {
        return Err(StdError::generic_err("invalid EVM chain namespace"));
    }
    deps.storage.set(NAMESPACE, namespace);
    Ok(Response::new())
}

#[entry_point]
pub fn sudo(deps: DepsMut, _: Env, msg: SudoMsg) -> StdResult<Response> {
    let SudoMsg::Bind {
        wasm_address,
        alias,
        counter,
    } = msg;

    let forward = key::<33>(FORWARD, wasm_address.as_slice())?;
    let reverse = key::<21>(REVERSE, alias.as_slice())?;
    if alias.as_slice().iter().all(|byte| *byte == 0) {
        return Err(StdError::generic_err("zero alias"));
    }

    let mut record = [0; 28];
    record[..20].copy_from_slice(alias.as_slice());
    record[20..].copy_from_slice(&counter.to_be_bytes());

    match (deps.storage.get(&forward), deps.storage.get(&reverse)) {
        (Some(existing), Some(owner))
            if existing == record
                && owner.as_slice() == wasm_address.as_slice() =>
        {
            return Ok(Response::new());
        }
        (None, None) => {}
        _ => return Err(StdError::generic_err("alias binding already exists")),
    }
    deps.storage.set(&forward, &record);
    deps.storage.set(&reverse, wasm_address.as_slice());
    Ok(Response::new()
        .add_attribute("wasm_address", wasm_address.to_hex())
        .add_attribute("evm_alias", alias.to_hex())
        .add_attribute("counter", counter.to_string()))
}

#[entry_point]
pub fn query(deps: Deps, _: Env, msg: QueryMsg) -> StdResult<Binary> {
    match msg {
        QueryMsg::Forward { wasm_address } => to_json_binary(&query_forward(
            deps.storage,
            wasm_address.as_slice(),
        )?),
        QueryMsg::Reverse { alias } => {
            let key = key::<21>(REVERSE, alias.as_slice())?;
            to_json_binary(&deps.storage.get(&key).map(HexBinary::from))
        }
    }
}

fn key<const N: usize>(direction: u8, address: &[u8]) -> StdResult<[u8; N]> {
    if address.len() != N - 1 {
        return Err(StdError::generic_err("invalid address length"));
    }
    let mut key = [direction; N];
    key[1..].copy_from_slice(address);
    Ok(key)
}

fn query_forward(
    storage: &dyn Storage,
    address: &[u8],
) -> StdResult<Option<Binding>> {
    let key = key::<33>(FORWARD, address)?;
    let Some(record) = storage.get(&key) else {
        return Ok(None);
    };
    if record.len() != 28 {
        return Err(StdError::generic_err("invalid forward alias record"));
    }
    let mut counter = [0; 8];
    counter.copy_from_slice(&record[20..]);
    Ok(Some(Binding {
        alias: HexBinary::from(record[..20].to_vec()),
        counter: u64::from_be_bytes(counter),
    }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use cosmwasm_std::from_json;
    use cosmwasm_std::testing::{mock_dependencies, mock_env};

    fn bind(
        deps: DepsMut,
        wasm: u8,
        evm: u8,
        counter: u64,
    ) -> StdResult<Response> {
        sudo(
            deps,
            mock_env(),
            SudoMsg::Bind {
                wasm_address: vec![wasm; 32].into(),
                alias: vec![evm; 20].into(),
                counter,
            },
        )
    }

    #[test]
    fn fixed_layout_and_queries() {
        let mut deps = mock_dependencies();
        bind(deps.as_mut(), 4, 7, 9).unwrap();
        bind(deps.as_mut(), 4, 7, 9).unwrap();
        let mut want = vec![7; 20];
        want.extend_from_slice(&9u64.to_be_bytes());
        assert_eq!(
            deps.storage.get(&key::<33>(FORWARD, &[4; 32]).unwrap()),
            Some(want)
        );
        let res = query(
            deps.as_ref(),
            mock_env(),
            QueryMsg::Reverse {
                alias: vec![7; 20].into(),
            },
        )
        .unwrap();
        assert_eq!(
            from_json::<Option<HexBinary>>(&res).unwrap(),
            Some(vec![4; 32].into())
        );
    }

    #[test]
    fn binding_cannot_be_overwritten() {
        let mut deps = mock_dependencies();
        bind(deps.as_mut(), 4, 7, 0).unwrap();
        assert!(bind(deps.as_mut(), 5, 7, 0).is_err());
        assert!(bind(deps.as_mut(), 4, 8, 0).is_err());
        assert!(bind(deps.as_mut(), 4, 7, 1).is_err());
        assert!(bind(deps.as_mut(), 5, 0, 0).is_err());
        assert_eq!(query_forward(&deps.storage, &[5; 32]).unwrap(), None);
        assert_eq!(
            query_forward(&deps.storage, &[4; 32])
                .unwrap()
                .unwrap()
                .alias
                .as_slice(),
            &[7; 20]
        );
    }
}
