use super::*;
use crate::cw::{testing::MockQuerier, Empty, Querier, QuerierResult, Uint256};
use crate::proto::cosmos::{
    base::v1beta1::Coin,
    slashing::v1beta1::ValidatorSigningInfo,
    staking::v1beta1::{Delegation, Validator},
};
use bech32::{ToBase32, Variant};
use prost::Message;
use std::cell::RefCell;

fn addr(prefix: &str, byte: u8) -> String {
    bech32::encode(prefix, [byte; 20].to_base32(), Variant::Bech32).unwrap()
}

#[test]
fn mixed_groups_and_legacy_balances() {
    let account = addr("nibi", 1);
    let op = addr("nibivaloper", 2);
    let cons = addr("nibivalcons", 3);
    let validator = Validator {
        operator_address: op.clone(),
        tokens: "43".into(),
        ..Default::default()
    };
    let delegation = Delegation {
        delegator_address: account.clone(),
        validator_address: op.clone(),
        shares: "5500000000000000000".into(),
    };
    let info = ValidatorSigningInfo {
        address: cons.clone(),
        start_height: 5,
        ..Default::default()
    };
    let mut mock = MockQuerier::default();
    let records = [
        (
            Module::Bank,
            [&[2, 20][..], &[1; 20], b"unibi"].concat(),
            Coin {
                denom: "unibi".into(),
                amount: Uint256::MAX.to_string(),
            }
            .encode_to_vec(),
        ),
        (Module::Bank, b"\0unibi".to_vec(), b"42".to_vec()),
        (
            Module::Staking,
            [&[0x21, 20][..], &[2; 20]].concat(),
            validator.encode_to_vec(),
        ),
        (
            Module::Staking,
            [&[0x31, 20][..], &[1; 20], &[20], &[2; 20]].concat(),
            delegation.encode_to_vec(),
        ),
        (
            Module::Slashing,
            [&[1, 20][..], &[3; 20]].concat(),
            info.encode_to_vec(),
        ),
    ];
    mock.update_ext_raw(move |module, key| {
        Ok(records
            .iter()
            .find(|(m, k, _)| *m == module && k == key)
            .map(|(_, _, v)| Binary::from(v.as_slice())))
    });
    let q = QuerierWrapper::<Empty>::new(&mock);
    let (
        balances,
        validators,
        supply,
        delegations,
        signing,
        raw,
        missing,
        empty,
    ) = q
        .query_ext_raw((
            BankBalances::new(&[&account], "unibi"),
            StakingValidators::new(&[&op]),
            BankSupply::new(&["unibi"]),
            StakingDelegations::new(&[(&account, &op)]),
            SlashingSigningInfos::new(&[&cons]),
            ExtKey::new(Module::Bank, b"\0unibi"),
            ExtKey::new(Module::Slashing, b"\0unibi"),
            ExtKeys::new(Module::Staking, &[] as &[Vec<u8>]),
        ))
        .unwrap();
    assert_eq!(balances, [RawRead::Value(Uint256::MAX)]);
    assert_eq!(validators, [RawRead::Value(validator)]);
    assert_eq!(supply, [RawRead::Value(Uint256::from(42u32))]);
    assert_eq!(delegations, [RawRead::Value(delegation)]);
    assert_eq!(signing, [RawRead::Value(info)]);
    assert_eq!(raw.unwrap().as_slice(), b"42");
    assert_eq!(missing, None);
    assert!(empty.is_empty());
    assert!(q.query_ext_raw(BankBalances::new(&[&op], "unibi")).is_err());
    assert!(q.query_ext_raw(StakingValidators::new(&[&cons])).is_err());
    assert!(q
        .query_ext_raw(SlashingSigningInfos::new(&[&account]))
        .is_err());
    assert!(q.query_ext_raw(BankSupply::new(&["!"])).is_err());
}

#[test]
fn malformed_amount_is_local_to_its_slot() {
    let mut mock = MockQuerier::default();
    mock.update_ext_raw(|_, key| {
        Ok(match key[2] {
            1 => Some(b"0".into()),
            2 => Some(b"012".into()),
            3 => Some(Binary::from(
                Coin {
                    denom: "other".into(),
                    amount: "1".into(),
                }
                .encode_to_vec(),
            )),
            4 => Some(Binary::from(format!("{}0", Uint256::MAX).as_bytes())),
            5 => Some(b"27".into()),
            _ => None,
        })
    });
    let q = QuerierWrapper::<Empty>::new(&mock);
    let accounts = [5, 2, 3, 4, 0, 1, 5].map(|i| addr("nibi", i));
    let (balances, raw) = q
        .query_ext_raw((
            BankBalances::new(&accounts, "unibi"),
            ExtKey::new(Module::Bank, &[2, 20, 2]),
        ))
        .unwrap();
    assert_eq!(raw.unwrap().as_slice(), b"012");
    assert!(balances[0].is_value());
    assert!(balances[1..4].iter().all(RawRead::is_err));
    assert!(balances[4].is_missing());
    assert_eq!(balances[5], RawRead::Value(Uint256::zero()));
    assert_eq!(
        balances[6].clone().into_option(),
        Some(Uint256::from(27u32))
    );
}

#[derive(Default)]
struct Host(RefCell<Vec<Vec<u8>>>);
impl Querier for Host {
    fn raw_query(&self, _: &[u8]) -> QuerierResult {
        unreachable!()
    }
    fn module_kv_read(&self, req: &[u8]) -> StdResult<Vec<u8>> {
        self.0.borrow_mut().push(req.to_vec());
        mock_read(req, &|_, key| Ok(Some(key.into())))
    }
}

#[test]
fn bounded_input_and_empty_groups() {
    let host = Host::default();
    let q = QuerierWrapper::<Empty>::new(&host);
    for (n, calls) in [(0, 0), (2047, 1), (2048, 1), (2049, 2), (4096, 2)] {
        let keys = vec![[9; 27]; n];
        let got = q.query_ext_raw(ExtKeys::new(Module::Bank, &keys)).unwrap();
        assert_eq!(got.len(), n);
        assert_eq!(host.0.take().len(), calls);
    }
    let keys = [vec![1; 65530], vec![2]];
    assert_eq!(
        q.query_ext_raw(ExtKeys::new(Module::Bank, &keys))
            .unwrap()
            .len(),
        2
    );
    let calls = host.0.take();
    assert_eq!(calls.len(), 2);
    assert_eq!(calls[0].len(), 65536);
    assert_eq!(calls[1], [1, 1, 0, 1, 0, 1, 2]);
    assert!(q.query_ext_raw(ExtKey::new(Module::Bank, &[])).is_err());
    assert!(q
        .query_ext_raw(ExtKey::new(Module::Bank, &vec![1; 65531]))
        .is_err());
    assert!(host.0.take().is_empty());
}

#[test]
fn resume_inside_and_between_groups() {
    let mut host = MockQuerier::default();
    host.update_ext_raw(|_, key| Ok(Some(vec![key[0]; 1048576 - 9].into())));
    let q = QuerierWrapper::<Empty>::new(&host);
    let (a, b, c) = q
        .query_ext_raw((
            ExtKey::new(Module::Bank, &[1]),
            ExtKeys::new(Module::Staking, &[[2], [3]]),
            ExtKey::new(Module::Slashing, &[4]),
        ))
        .unwrap();
    assert_eq!(a.unwrap()[0], 1);
    assert_eq!(b[0].as_ref().unwrap()[0], 2);
    assert_eq!(b[1].as_ref().unwrap()[0], 3);
    assert_eq!(c.unwrap()[0], 4);
    host.update_ext_raw(|_, _| Ok(Some(vec![0; 1048576 - 8].into())));
    assert!(QuerierWrapper::<Empty>::new(&host)
        .query_ext_raw(ExtKey::new(Module::Bank, &[1]))
        .is_err());
}

#[test]
fn reject_invalid_frames() {
    struct Bad(&'static [u8]);
    impl Querier for Bad {
        fn raw_query(&self, _: &[u8]) -> QuerierResult {
            unreachable!()
        }
        fn module_kv_read(&self, _: &[u8]) -> StdResult<Vec<u8>> {
            Ok(self.0.to_vec())
        }
    }
    for frame in [
        &[][..],
        &[1, 1, 0, 0],
        &[1, 0, 0, 1, 0, 0, 0, 0, 1],
        &[1, 0, 0, 1, 1, 0, 0, 0, 1, 7],
        &[1, 0, 0, 1, 0, 0, 0, 0, 0, 9],
        &[1, 0, 0, 2],
        &[1, 1, 0, 1, 0, 0, 0, 0, 0],
        &[1, 0, 0, 1, 3, 0, 0, 0, 0],
    ] {
        assert!(QuerierWrapper::<Empty>::new(&Bad(frame))
            .query_ext_raw(ExtKey::new(Module::Bank, b"a"))
            .is_err());
    }
}
