use nibiru_node_types::{BlockCtx, KvRead, MemStore};
use nibiru_std::proto::cosmos::auth::v1beta1::BaseAccount;
use nibiru_std::proto::cosmos::base::v1beta1::Coin as ProtoCoin;
use nibiru_std::proto::cosmos::vesting::v1beta1::{BaseVestingAccount, ContinuousVestingAccount};

use super::*;
use crate::{module_address, Account, FEE_COLLECTOR};

const A: [u8; 20] = [1; 20];
const B: [u8; 20] = [2; 20];

fn unibi(n: u64) -> Vec<Coin> {
    vec![Coin::new(DENOM_UNIBI, U256::from(n))]
}

fn wei(n: u64) -> U256 {
    U256::from(n)
}

#[test]
fn wei_carries_and_borrows_at_one_micronibi() {
    let (bank, mut s) = (NativeBank, MemStore::default());
    bank.add_wei(&mut s, &A, WEI_PER_UNIBI - wei(1)).unwrap();
    assert_eq!(bank.balance(&s, &A, DENOM_UNIBI).unwrap(), U256::ZERO);
    bank.add_wei(&mut s, &A, wei(2)).unwrap();
    assert_eq!(bank.balance(&s, &A, DENOM_UNIBI).unwrap(), wei(1));
    assert_eq!(bank.wei_balance(&s, &A).unwrap(), WEI_PER_UNIBI + wei(1));

    bank.sub_wei(&mut s, &A, wei(2)).unwrap();
    assert_eq!(bank.balance(&s, &A, DENOM_UNIBI).unwrap(), U256::ZERO);
    assert_eq!(bank.wei_balance(&s, &A).unwrap(), WEI_PER_UNIBI - wei(1));

    assert!(bank.sub_wei(&mut s, &A, WEI_PER_UNIBI).is_err());
    assert_eq!(take_wei_block_delta(&mut s).unwrap(), (false, WEI_PER_UNIBI - wei(1)));
    bank.sub_wei(&mut s, &A, WEI_PER_UNIBI - wei(1)).unwrap();
    assert_eq!(take_wei_block_delta(&mut s).unwrap(), (true, WEI_PER_UNIBI - wei(1)));
    assert!(s.0.is_empty(), "zero balances leave no records: {:?}", s.0);
}

#[test]
fn records_use_the_go_layout() {
    let mut s = MemStore::default();
    NativeBank.mint(&mut s, &A, &unibi(7)).unwrap();
    NativeBank.add_wei(&mut s, &A, wei(5)).unwrap();
    let get = |key: &[u8]| s.get(&[b"bank\x00\x01", key].concat()).unwrap();
    assert_eq!(get(b"\x00unibi").unwrap(), b"7");
    assert_eq!(get(&[b"\x02\x14", &A[..], b"unibi"].concat()).unwrap(), b"7");
    assert_eq!(get(&[b"\x03unibi\x00\x14", &A[..]].concat()).unwrap(), [0]);
    let text = bech32_address(&A);
    assert!(text.starts_with("nibi1"));
    let rest = get(&[&[15], text.as_bytes(), &[0]].concat()).unwrap();
    assert_eq!((rest.len(), rest[31]), (32, 5));
}

#[test]
fn send_moves_coins_and_creates_the_recipient() {
    let (bank, ctx, mut s) = (NativeBank, BlockCtx::default(), MemStore::default());
    bank.mint(&mut s, &A, &unibi(10)).unwrap();
    let events = bank.send(&ctx, &mut s, &A, &B, &unibi(4)).unwrap();
    let kinds: Vec<_> = events.iter().map(|e| e.kind.as_str()).collect();
    assert_eq!(kinds, ["coin_spent", "coin_received", "transfer", "wei_change", "message"]);
    assert_eq!(bank.balance(&s, &A, DENOM_UNIBI).unwrap(), wei(6));
    assert_eq!(bank.balance(&s, &B, DENOM_UNIBI).unwrap(), wei(4));
    assert_eq!(bank.supply(&s, DENOM_UNIBI).unwrap(), wei(10));
    assert!(matches!(Accounts::get(&s, &B).unwrap(), Some(Account::Eth(_))));

    let err = bank.send(&ctx, &mut s, &A, &B, &unibi(7)).unwrap_err();
    assert!(matches!(err, Error::Abci { codespace: "sdk", code: 5, .. }), "{err}");
    // Self-sends must not create coins.
    bank.send(&ctx, &mut s, &A, &A, &unibi(6)).unwrap();
    assert_eq!(bank.balance(&s, &A, DENOM_UNIBI).unwrap(), wei(6));
    bank.burn(&ctx, &mut s, &A, &unibi(6)).unwrap();
    assert_eq!(bank.supply(&s, DENOM_UNIBI).unwrap(), wei(4));
}

#[test]
fn unsorted_duplicate_and_zero_coins_are_rejected() {
    let (bank, ctx, mut s) = (NativeBank, BlockCtx::default(), MemStore::default());
    let c = |d: &str, n: u64| Coin::new(d, wei(n));
    for bad in [
        vec![c("bbb", 1), c("aaa", 1)],
        vec![c("aaa", 1), c("aaa", 1)],
        vec![c("aaa", 0)],
        vec![c("a", 1)],
        vec![c("1aa", 1)],
    ] {
        let err = bank.send(&ctx, &mut s, &A, &B, &bad).unwrap_err();
        assert!(matches!(err, Error::Abci { code: 10, .. }), "{bad:?}: {err}");
    }
}

#[test]
fn vesting_coins_stay_locked_until_they_vest() {
    let (bank, mut s) = (NativeBank, MemStore::default());
    bank.mint(&mut s, &A, &unibi(100)).unwrap();
    let account = Account::Continuous(ContinuousVestingAccount {
        base_vesting_account: Some(BaseVestingAccount {
            base_account: Some(BaseAccount::default()),
            original_vesting: vec![ProtoCoin { denom: "unibi".into(), amount: "100".into() }],
            end_time: 200,
            ..Default::default()
        }),
        start_time: 100,
    });
    Accounts::set(&mut s, &A, &account).unwrap();
    let at = |secs: i64| BlockCtx { time_unix_nanos: secs * 1_000_000_000, ..Default::default() };
    assert!(bank.send(&at(100), &mut s.clone(), &A, &B, &unibi(1)).is_err());
    assert!(bank.send(&at(150), &mut s.clone(), &A, &B, &unibi(51)).is_err());
    bank.send(&at(150), &mut s.clone(), &A, &B, &unibi(50)).unwrap();
    bank.send(&at(200), &mut s, &A, &B, &unibi(100)).unwrap();
}

#[test]
fn module_accounts_are_created_once() {
    let mut s = MemStore::default();
    Accounts::create(&mut s, &A).unwrap();
    let addr = Accounts::ensure_module(&mut s, FEE_COLLECTOR, &[]).unwrap();
    assert_eq!(addr, module_address(FEE_COLLECTOR));
    let before = s.0.clone();
    Accounts::ensure_module(&mut s, FEE_COLLECTOR, &[]).unwrap();
    assert_eq!(s.0, before);
    assert_eq!(Accounts::get(&s, &addr).unwrap().unwrap().base().account_number, 1);
}
