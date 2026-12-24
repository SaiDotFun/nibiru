//! The custom queries of system contracts, as Go's `HostQuery` functions of
//! x/mint and x/distribution answer them.

use nibiru_node_fees::{
    check_recipient, module_address, parse_bech32_address, Bank, GasKv,
    NativeBank,
};
use nibiru_node_types::{GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{self as wasm, encode_address, keys, sdk};
use serde::de::IgnoredAny;
use serde::Deserialize;
use serde_json::{json, Value};

use crate::mint::MINT;
use crate::modules::unsupported;
use crate::sudo::{has_role, paid_sudoers};

const DISTRIBUTION: &str = "x/distribution";

#[derive(Deserialize)]
struct Role {
    role: String,
}

#[derive(Deserialize)]
struct Address {
    address: String,
}

#[derive(Deserialize)]
struct Sender {
    sender: String,
}

#[derive(Deserialize)]
struct DistributionQuery {
    x_contract: Option<Role>,
    blocked_addr: Option<Address>,
}

#[derive(Deserialize)]
struct MintQuery {
    chain_params: Option<Sender>,
    mint_balance: Option<IgnoredAny>,
    unibi_supply: Option<IgnoredAny>,
}

/// `role` is the calling contract's. It is empty for an ordinary contract,
/// which may ask what x/mint may.
pub(crate) fn answer(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    role: &str,
    data: &str,
) -> wasm::Result<Vec<u8>> {
    let answer = match role {
        "" | MINT => mint(store, gas, data)?,
        DISTRIBUTION => distribution(&GasKv::new(store, gas), data)?,
        _ => return Err(unsupported(format!("custom query for {role}"))),
    };
    Ok(answer.to_string().into_bytes())
}

/// An error without a code of its own, as Go returns it here.
fn plain(error: impl std::fmt::Display) -> wasm::Error {
    wasm::Error::undefined(error.to_string())
}

fn mint(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    data: &str,
) -> wasm::Result<Value> {
    // Without the contract Go refuses the query, after this read.
    if GasKv::new(store, gas)
        .get(&keys::x_contract(MINT))?
        .is_none()
    {
        return Err(unsupported("custom".into()));
    }
    let query: MintQuery = serde_json::from_str(data).map_err(plain)?;
    if let Some(Sender { sender }) = query.chain_params {
        let actor = parse_bech32_address(&sender).map_err(plain)?;
        let actor = encode_address(&actor);
        let sudoers = paid_sudoers(store, gas)?.unwrap_or_default();
        Ok(json!(has_role(&sudoers, &actor, "chain_params")))
    } else if query.mint_balance.is_some() {
        let mint = module_address("inflation");
        let amount =
            NativeBank.balance(&GasKv::new(store, gas), &mint, "unibi")?;
        Ok(json!(amount.to_string()))
    } else if query.unibi_supply.is_some() {
        Ok(json!(NativeBank
            .supply(&GasKv::new(store, gas), "unibi")?
            .to_string()))
    } else {
        Err(unsupported("custom".into()))
    }
}

fn distribution(store: &dyn KvRead, data: &str) -> wasm::Result<Value> {
    let query: DistributionQuery = serde_json::from_str(data).map_err(plain)?;
    if let Some(Role { role }) = query.x_contract {
        let address = store.get(&keys::x_contract(&role))?;
        Ok(json!(address.map(|a| encode_address(&a))))
    } else if let Some(Address { address }) = query.blocked_addr {
        let bytes = parse_bech32_address(&address).map_err(plain)?;
        Ok(json!(check_recipient(&bytes, &address).is_err()))
    } else {
        Err(sdk::UNKNOWN_REQUEST.wrap("x-distribution query"))
    }
}

#[cfg(test)]
mod tests {
    use nibiru_node_fees::TxGas;
    use nibiru_node_store::store_key;
    use nibiru_node_types::MemStore;

    use super::*;
    use crate::modules::sudo_key;
    use nibiru_std::proto::nibiru::sudo::{RoleMembers, Sudoers};
    use prost::Message;

    fn ask(store: &MemStore, role: &str, data: &str) -> Result<String, String> {
        let gas = &mut TxGas::finite(1_000_000);
        answer(&mut store.clone(), gas, role, data)
            .map(|a| String::from_utf8(a).unwrap())
            .map_err(|e| e.to_string())
    }

    #[test]
    fn x_distribution_learns_which_addresses_are_blocked() {
        let mut store = MemStore::default();
        store.set(&keys::x_contract("x/staking"), &[2; 32]).unwrap();
        let blocked = |address: &[u8]| {
            let address = encode_address(address);
            let data =
                format!(r#"{{"blocked_addr":{{"address":"{address}"}}}}"#);
            ask(&store, DISTRIBUTION, &data).unwrap()
        };
        assert_eq!(blocked(&[1; 20]), "false");
        assert_eq!(blocked(&module_address("distribution")), "true");
        let ask = |data| ask(&store, DISTRIBUTION, data);
        assert!(ask(r#"{"blocked_addr":{"address":"nibi1nope"}}"#).is_err());
        assert!(ask(r#"{"mint_balance":{}}"#).is_err());
        let role = r#"{"x_contract":{"role":"x/staking"},"other":{}}"#;
        let want = format!("\"{}\"", encode_address(&[2; 32]));
        assert_eq!(ask(role).unwrap(), want);
    }

    #[test]
    fn x_mint_queries_need_the_contract() {
        let mut store = MemStore::default();
        let (root, member) =
            (encode_address(&[1; 20]), encode_address(&[2; 20]));
        let sudoers = Sudoers {
            root: root.clone(),
            roles: vec![RoleMembers {
                role: "chain_params".into(),
                members: vec![member.clone()],
            }],
        };
        store.set(&sudo_key(1), &sudoers.encode_to_vec()).unwrap();
        store.set(&store_key("bank", b"\0unibi"), b"70").unwrap();
        let supply = r#"{"unibi_supply":{}}"#;
        assert!(ask(&store, "", supply).is_err());

        store.set(&keys::x_contract(MINT), &[3; 32]).unwrap();
        for role in ["", MINT] {
            assert_eq!(ask(&store, role, supply).unwrap(), "\"70\"");
            let balance = ask(&store, role, r#"{"mint_balance":{}}"#);
            assert_eq!(balance.unwrap(), "\"0\"");
            let other = encode_address(&[4; 20]);
            for (sender, may) in
                [(&root, "true"), (&member, "true"), (&other, "false")]
            {
                let data =
                    format!(r#"{{"chain_params":{{"sender":"{sender}"}}}}"#);
                assert_eq!(ask(&store, role, &data).unwrap(), may);
            }
            assert!(ask(&store, role, "{}").is_err());
        }
        assert!(ask(&store, "x/gov", supply).is_err());
    }
}
