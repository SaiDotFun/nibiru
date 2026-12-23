use std::cell::Cell;
use std::collections::{BTreeMap, BTreeSet};

use nibiru_std::cw::testing::{
    mock_env, mock_info, MockApi, MockQuerier, MOCK_CONTRACT_ADDR,
};
use nibiru_std::cw::{
    coins as cw_coins, from_json, DenomMetadata, DenomUnit, Empty, Int256,
    MemoryStorage, Order, OwnedDeps, Record, Response, Storage, Uint256,
};
use serde::de::DeserializeOwned;
use sha2::{Digest, Sha256};

use crate::contract::{execute, instantiate, sudo};
use crate::error::{ContractError, Result};
use crate::msg::*;
use crate::query::query;
use crate::state::{self, *};

/// Memory storage that can be copied, to drop the writes of a failed
/// message as the host does, and that counts reads and writes.
#[derive(Default)]
pub struct Store {
    data: MemoryStorage,
    reads: Cell<usize>,
    writes: usize,
}

impl Clone for Store {
    fn clone(&self) -> Self {
        let mut data = MemoryStorage::new();
        for (key, value) in self.data.range(None, None, Order::Ascending) {
            data.set(&key, &value);
        }
        Self {
            data,
            ..Self::default()
        }
    }
}

impl Storage for Store {
    fn get(&self, key: &[u8]) -> Option<Vec<u8>> {
        self.reads.set(self.reads.get() + 1);
        self.data.get(key)
    }
    fn set(&mut self, key: &[u8], value: &[u8]) {
        self.writes += 1;
        self.data.set(key, value)
    }
    fn remove(&mut self, key: &[u8]) {
        self.writes += 1;
        self.data.remove(key)
    }
    fn range<'a>(
        &'a self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        order: Order,
    ) -> Box<dyn Iterator<Item = Record> + 'a> {
        self.data.range(start, end, order)
    }
}

pub type Deps = OwnedDeps<Store, MockApi, MockQuerier, Empty>;

pub fn mock() -> Deps {
    OwnedDeps {
        storage: Store::default(),
        api: MockApi::default(),
        querier: MockQuerier::default(),
        custom_query_type: Default::default(),
    }
}

/// Sums every balance and wei remainder, and checks them against supply, the
/// net wei change and the holder index.
pub fn check_supply(store: &Store) {
    let one = Uint256::from(WEI_PER_UNIBI);
    let mut sums = BTreeMap::<String, Uint256>::new();
    let mut held = BTreeSet::new();
    for (key, value) in store.range(Some(&[2]), Some(&[3]), Order::Ascending) {
        let split = 2 + key[1] as usize;
        let denom = String::from_utf8(key[split..].to_vec()).unwrap();
        let amount: Uint256 =
            std::str::from_utf8(&value).unwrap().parse().unwrap();
        assert!(!amount.is_zero());
        held.insert([denom.as_bytes(), &[0], &key[1..split]].concat());
        *sums.entry(denom).or_default() += amount;
    }
    let index: BTreeSet<_> = store
        .range(Some(&[3]), Some(&[4]), Order::Ascending)
        .map(|(key, _)| key[1..].to_vec())
        .collect();
    assert_eq!(index, held, "holder index");

    let supply: BTreeMap<_, _> = total_supply(store, None, u32::MAX)
        .unwrap()
        .into_iter()
        .map(|coin| (coin.denom, coin.amount))
        .collect();
    let mut wei = Uint256::zero();
    for (_, remainder) in wei_remainders(store, None, u32::MAX).unwrap() {
        assert!(!remainder.is_zero() && remainder < one);
        wei += remainder;
    }
    let of = |map: &BTreeMap<String, Uint256>| {
        map.get(NIBI).copied().unwrap_or_default() * one
    };
    let held = int(of(&sums) + wei);
    let net = NET_WEI.may_load(store).unwrap().unwrap_or_default();
    assert_eq!(held, int(of(&supply)) + net, "NIBI in wei");

    let others = |map: BTreeMap<String, Uint256>| -> Vec<_> {
        map.into_iter().filter(|(denom, _)| denom != NIBI).collect()
    };
    assert_eq!(others(sums), others(supply));
}

/// Sets the net wei change from imported records.
pub fn import_net_wei(store: &mut Store) {
    let one = Uint256::from(WEI_PER_UNIBI);
    let mut held = Uint256::zero();
    for (key, value) in store.range(Some(&[2]), Some(&[3]), Order::Ascending) {
        if &key[2 + key[1] as usize..] == NIBI.as_bytes() {
            let text = std::str::from_utf8(&value).unwrap();
            held += text.parse::<Uint256>().unwrap() * one;
        }
    }
    for (_, remainder) in wei_remainders(store, None, u32::MAX).unwrap() {
        held += remainder;
    }
    let supply = state::supply(store, NIBI).unwrap() * one;
    NET_WEI.save(store, &(int(held) - int(supply))).unwrap();
}

fn int(amount: Uint256) -> Int256 {
    Int256::from_be_bytes(amount.to_be_bytes())
}

fn address(seed: u8) -> String {
    use bech32::{ToBase32, Variant};
    bech32::encode("nibi", [seed; 20].to_base32(), Variant::Bech32).unwrap()
}

fn big(amount: u64) -> Uint256 {
    amount.into()
}

const ALICE: u8 = 1;
const BOB: u8 = 2;
const CAROL: u8 = 3;
const GOV: u8 = 9;
const FACTORY: u8 = 10;
const POOL: u8 = 11;

fn coin(amount: u128, denom: &str) -> Coin {
    Coin {
        denom: denom.to_string(),
        amount: amount.into(),
    }
}

fn setup() -> Deps {
    let mut deps = mock();
    let account = |seed, coins| Balance {
        address: address(seed),
        coins,
    };
    let msg = InstantiateMsg {
        policy: Policy {
            authority: address(GOV),
            default_send_enabled: true,
            send_enabled: BTreeMap::new(),
            blocked: [address(FACTORY), FEE_COLLECTOR.to_string()].into(),
        },
        minters: vec![NamedMinter {
            name: "tokenfactory".to_string(),
            minter: Minter {
                account: address(FACTORY),
                denoms: vec!["tf/*".to_string()],
                mint: true,
                burn: true,
            },
        }],
        genesis: Genesis {
            balances: vec![
                account(ALICE, vec![coin(1000, NIBI), coin(50, "uusd")]),
                account(BOB, vec![coin(10, NIBI)]),
            ],
            supply: vec![coin(1010, NIBI), coin(50, "uusd")],
            wei: vec![WeiRemainder {
                address: address(CAROL),
                wei: 7u64.into(),
            }],
            metadata: vec![],
        },
    };
    instantiate(deps.as_mut(), mock_env(), mock_info("host", &[]), msg)
        .unwrap();
    check_supply(&deps.storage);
    deps
}

/// Runs a host message, and drops its writes if it fails.
fn host(deps: &mut Deps, msg: SudoMsg) -> Result<Response> {
    let before = deps.storage.clone();
    let result = sudo(deps.as_mut(), mock_env(), msg);
    if result.is_err() {
        deps.storage = before;
    }
    check_supply(&deps.storage);
    result
}

fn call(deps: &mut Deps, sender: u8, msg: ExecuteMsg) -> Result<Response> {
    let info = mock_info(&address(sender), &[]);
    let before = deps.storage.clone();
    let result = execute(deps.as_mut(), mock_env(), info, msg);
    if result.is_err() {
        deps.storage = before;
    }
    check_supply(&deps.storage);
    result
}

fn ask<T: DeserializeOwned>(deps: &Deps, msg: QueryMsg) -> T {
    from_json(query(deps.as_ref(), mock_env(), msg).unwrap()).unwrap()
}

fn balance_of(deps: &Deps, seed: u8, denom: &str) -> Uint256 {
    let account = Account::parse(&address(seed)).unwrap();
    state::balance(&deps.storage, &account, denom).unwrap()
}

fn send(from: u8, to: u8, amount: Vec<Coin>, locked: Vec<Coin>) -> SudoMsg {
    SudoMsg::Send {
        from: address(from),
        to: address(to),
        amount,
        locked,
    }
}

fn wei(seed: u8, amount: u128, add: bool) -> WeiChange {
    let (address, wei) = (address(seed), amount.into());
    if add {
        WeiChange::Add { address, wei }
    } else {
        WeiChange::Sub { address, wei }
    }
}

#[test]
fn raw_keys_and_values_are_stable() {
    let deps = setup();
    let key = [&[0x02, 20][..], &[ALICE; 20], b"unibi"].concat();
    assert_eq!(deps.storage.get(&key).unwrap(), b"1000");
    let account = Account::parse(&address(ALICE)).unwrap();
    assert_eq!(balance_key(&account, NIBI), key);
    let supply = [&[0x00][..], b"unibi"].concat();
    assert_eq!(deps.storage.get(&supply).unwrap(), b"1010");
    let holder = [&[0x03][..], b"uusd\0", &[20], &[ALICE; 20]].concat();
    assert_eq!(deps.storage.get(&holder).unwrap(), [0]);
    let wei = [&[0x0f][..], address(CAROL).as_bytes(), &[0]].concat();
    assert_eq!(
        deps.storage.get(&wei).unwrap(),
        Uint256::from(7u64).to_be_bytes()
    );
    // No JSON record may fall under a one-byte namespace.
    assert!(b"policy"[0].min(b"minter/"[0]).min(b"net_wei"[0]) > WEI);
}

#[test]
fn fee_collector_is_the_module_address() {
    let hash = Sha256::digest(b"fee_collector");
    let key = balance_key(&Account::parse(FEE_COLLECTOR).unwrap(), NIBI);
    assert_eq!(key[2..22], hash[..20]);
}

#[test]
fn transfers_stay_within_their_read_budget() {
    let cost = |msg: SudoMsg| {
        let mut deps = setup();
        deps.storage = deps.storage.clone(); // resets the counters
        sudo(deps.as_mut(), mock_env(), msg).unwrap();
        (deps.storage.reads.get(), deps.storage.writes)
    };
    let nibi = || vec![coin(5, NIBI)];
    // Two balances, plus the policy when send restrictions apply.
    assert_eq!(cost(send(ALICE, BOB, nibi(), vec![])), (3, 2));
    let attach = SudoMsg::AttachFunds {
        from: address(ALICE),
        contract: address(BOB),
        amount: nibi(),
        locked: vec![],
    };
    assert_eq!(cost(attach), (3, 2));
    let fee = SudoMsg::PayFee {
        payer: address(ALICE),
        amount: nibi(),
        locked: vec![],
    };
    // The collector's first coin also adds its holder record.
    assert_eq!(cost(fee), (2, 3));
    let change_wei = |amount| SudoMsg::ChangeWei {
        changes: vec![wei(ALICE, amount, false), wei(BOB, amount, true)],
    };
    // Borrowing from unibi reads the balance and the remainder of the payer.
    assert_eq!(cost(change_wei(1)), (3, 3));
    assert_eq!(cost(change_wei(2_000_000_000_001)), (4, 4));
}

#[test]
fn send_restrictions() {
    let mut deps = setup();
    let usd = || vec![coin(1, "uusd")];
    let blocked = host(&mut deps, send(ALICE, FACTORY, usd(), vec![]));
    assert_eq!(blocked, Err(ContractError::Blocked(address(FACTORY))));

    let disable = |enabled| ExecuteMsg::SetSendEnabled {
        send_enabled: vec![SendEnabled {
            denom: "uusd".to_string(),
            enabled,
        }],
        use_default_for: vec![],
    };
    let denied = call(&mut deps, ALICE, disable(false));
    assert!(matches!(denied, Err(ContractError::Unauthorized(_))));
    call(&mut deps, GOV, disable(false)).unwrap();
    let disabled = host(&mut deps, send(ALICE, BOB, usd(), vec![]));
    assert_eq!(disabled, Err(ContractError::SendDisabled("uusd".into())));
    // Fees and protocol transfers ignore the restriction, as in Go.
    let fee = SudoMsg::PayFee {
        payer: address(ALICE),
        amount: usd(),
        locked: vec![],
    };
    host(&mut deps, fee).unwrap();

    // An override outlives a change of the default.
    call(&mut deps, GOV, disable(true)).unwrap();
    let off = ExecuteMsg::SetDefaultSendEnabled { enabled: false };
    call(&mut deps, GOV, off).unwrap();
    host(&mut deps, send(ALICE, BOB, usd(), vec![])).unwrap();
    let nibi = host(&mut deps, send(ALICE, BOB, vec![coin(1, NIBI)], vec![]));
    assert_eq!(nibi, Err(ContractError::SendDisabled(NIBI.into())));

    let set_blocked = |blocked| SudoMsg::SetBlocked {
        address: address(BOB),
        blocked,
    };
    host(&mut deps, set_blocked(true)).unwrap();
    assert!(host(&mut deps, send(ALICE, BOB, usd(), vec![])).is_err());
    host(&mut deps, set_blocked(false)).unwrap();
    host(&mut deps, send(ALICE, BOB, usd(), vec![])).unwrap();
}

#[test]
fn locked_coins_are_not_spendable() {
    let mut deps = setup();
    let locked = || vec![coin(995, NIBI)];
    let too_much = send(ALICE, BOB, vec![coin(6, NIBI)], locked());
    assert_eq!(
        host(&mut deps, too_much),
        Err(ContractError::InsufficientFunds {
            denom: NIBI.to_string(),
            spendable: 5u64.into(),
            needed: 6u64.into(),
        })
    );
    host(&mut deps, send(ALICE, BOB, vec![coin(5, NIBI)], locked())).unwrap();
    // The balance is now exactly the locked amount. Losing more, which a
    // slash can do, stops every spend.
    let nibi = vec![coin(1, NIBI)];
    let more = vec![coin(996, NIBI)];
    assert!(matches!(
        host(&mut deps, send(ALICE, BOB, nibi.clone(), more)),
        Err(ContractError::LockedExceedsBalance { .. })
    ));
    // Locked coins may be delegated.
    let delegate = SudoMsg::Delegate {
        delegator: address(ALICE),
        pool: address(POOL),
        amount: nibi,
    };
    host(&mut deps, delegate).unwrap();
    assert_eq!(balance_of(&deps, POOL, NIBI), big(1));
}

#[test]
fn malformed_input_is_rejected() {
    let mut deps = setup();
    for amount in [
        vec![],
        vec![coin(0, NIBI)],
        vec![coin(1, "uusd"), coin(1, NIBI)],
        vec![coin(1, NIBI), coin(1, NIBI)],
        vec![coin(1, "1x")],
        vec![coin(1, "uu sd")],
    ] {
        let result = host(&mut deps, send(ALICE, BOB, amount, vec![]));
        assert!(result.is_err());
    }
    for bad in [
        "",
        "nibi1",
        "cosmos1qyqszqgpqyqszqgpqyqszqgpqyqszqgpjnp7du",
        &address(BOB)[..40],
    ] {
        assert!(Account::parse(bad).is_err(), "{bad}");
    }
    // An address in capitals is the same account.
    let upper = Account::parse(&address(BOB).to_uppercase()).unwrap();
    assert_eq!(upper, Account::parse(&address(BOB)).unwrap());

    let mut info = mock_info(&address(GOV), &[]);
    info.funds = cw_coins(1, NIBI);
    let msg = ExecuteMsg::SetDefaultSendEnabled { enabled: false };
    assert!(execute(deps.as_mut(), mock_env(), info, msg).is_err());
}

#[test]
fn minters_are_limited_to_their_grant() {
    let mut deps = setup();
    let gold = || vec![coin(100, "tf/a/gold")];
    let mint = |amount, to: Option<u8>| ExecuteMsg::Mint {
        minter: "tokenfactory".to_string(),
        amount,
        to: to.map(address),
    };
    let burn = |amount| ExecuteMsg::Burn {
        minter: "tokenfactory".to_string(),
        amount,
    };
    // Another sender, another denom, and a blocked recipient.
    assert!(call(&mut deps, ALICE, mint(gold(), None)).is_err());
    assert!(
        call(&mut deps, FACTORY, mint(vec![coin(1, NIBI)], None)).is_err()
    );
    assert!(call(&mut deps, FACTORY, mint(gold(), Some(FACTORY))).is_err());

    call(&mut deps, FACTORY, mint(gold(), Some(BOB))).unwrap();
    call(&mut deps, FACTORY, mint(gold(), None)).unwrap();
    assert_eq!(balance_of(&deps, BOB, "tf/a/gold"), big(100));
    // A contract burns only what the minter holds.
    call(&mut deps, FACTORY, burn(gold())).unwrap();
    assert!(call(&mut deps, FACTORY, burn(gold())).is_err());

    let take = SudoMsg::Burn {
        minter: "tokenfactory".to_string(),
        amount: vec![coin(40, "tf/a/gold")],
        from: Some(address(BOB)),
        locked: vec![],
    };
    host(&mut deps, take).unwrap();
    let supply: Coin = ask(
        &deps,
        QueryMsg::Supply {
            denom: "tf/a/gold".to_string(),
        },
    );
    assert_eq!(supply.amount, big(60));

    let remove = SudoMsg::SetMinter {
        name: "tokenfactory".to_string(),
        minter: None,
    };
    host(&mut deps, remove).unwrap();
    assert!(call(&mut deps, FACTORY, mint(gold(), None)).is_err());
}

#[test]
fn amounts_above_128_bits() {
    let mut deps = setup();
    let huge = |amount| {
        vec![Coin {
            denom: "tf/a/gold".to_string(),
            amount,
        }]
    };
    let mint = |amount| SudoMsg::Mint {
        minter: "tokenfactory".to_string(),
        amount: huge(amount),
        to: Some(address(ALICE)),
    };
    host(&mut deps, mint(Uint256::MAX)).unwrap();
    host(&mut deps, send(ALICE, BOB, huge(Uint256::MAX), vec![])).unwrap();
    assert_eq!(balance_of(&deps, BOB, "tf/a/gold"), Uint256::MAX);
    assert!(matches!(
        host(&mut deps, mint(1u64.into())),
        Err(ContractError::Overflow(_))
    ));
}

#[test]
fn wei_carries_and_borrows() {
    let mut deps = setup();
    let total = |deps: &Deps, seed| -> Uint256 {
        let address = address(seed);
        ask(deps, QueryMsg::WeiBalance { address })
    };
    let change = |changes| SudoMsg::ChangeWei { changes };
    // Seven wei plus one unibi less seven carries to exactly one unibi.
    let carry = change(vec![wei(CAROL, 999_999_999_993, true)]);
    host(&mut deps, carry).unwrap();
    assert_eq!(balance_of(&deps, CAROL, NIBI), big(1));
    assert_eq!(total(&deps, CAROL), big(WEI_PER_UNIBI));
    let left: Vec<WeiRemainder> = ask(
        &deps,
        QueryMsg::WeiRemainders {
            start_after: None,
            limit: None,
        },
    );
    assert_eq!(left, vec![]);

    // Taking one wei borrows the unibi back.
    host(&mut deps, change(vec![wei(CAROL, 1, false)])).unwrap();
    assert_eq!(balance_of(&deps, CAROL, NIBI), Uint256::zero());
    assert_eq!(total(&deps, CAROL), big(WEI_PER_UNIBI - 1));

    let short = change(vec![wei(CAROL, WEI_PER_UNIBI.into(), false)]);
    assert!(matches!(
        host(&mut deps, short),
        Err(ContractError::InsufficientWei { .. })
    ));
    // Coins sent as unibi leave the remainder alone.
    host(&mut deps, send(ALICE, CAROL, vec![coin(3, NIBI)], vec![])).unwrap();
    assert_eq!(total(&deps, CAROL), big(4 * WEI_PER_UNIBI - 1));
    let net: Int256 = ask(&deps, QueryMsg::NetWei {});
    assert_eq!(net, Int256::from(WEI_PER_UNIBI - 1));

    let max = WeiChange::Add {
        address: address(BOB),
        wei: Uint256::MAX,
    };
    assert!(host(&mut deps, change(vec![max])).is_err());
}

#[test]
fn genesis_is_checked() {
    let start = |genesis| {
        let msg = InstantiateMsg {
            policy: Policy {
                authority: address(GOV),
                default_send_enabled: true,
                send_enabled: BTreeMap::new(),
                blocked: BTreeSet::new(),
            },
            minters: vec![],
            genesis,
        };
        let info = mock_info(MOCK_CONTRACT_ADDR, &[]);
        instantiate(mock().as_mut(), mock_env(), info, msg)
    };
    let alice = || Balance {
        address: address(ALICE),
        coins: vec![coin(5, NIBI)],
    };
    let twice = Genesis {
        balances: vec![alice(), alice()],
        ..Default::default()
    };
    let wrong_supply = Genesis {
        balances: vec![alice()],
        supply: vec![coin(6, NIBI)],
        ..Default::default()
    };
    let whole_unibi = Genesis {
        wei: vec![WeiRemainder {
            address: address(ALICE),
            wei: WEI_PER_UNIBI.into(),
        }],
        ..Default::default()
    };
    for genesis in [twice, wrong_supply, whole_unibi] {
        let result = start(genesis);
        assert!(matches!(result, Err(ContractError::InvalidGenesis(_))));
    }
    start(Genesis::default()).unwrap();
}

#[test]
fn metadata_and_pages() {
    let mut deps = setup();
    let metadata = DenomMetadata {
        description: "Gold".to_string(),
        denom_units: vec![DenomUnit {
            denom: "tf/a/gold".to_string(),
            exponent: 0,
            aliases: vec!["g".to_string()],
        }],
        base: "tf/a/gold".to_string(),
        display: "tf/a/gold".to_string(),
        name: "Gold".to_string(),
        symbol: "GOLD".to_string(),
        uri: String::new(),
        uri_hash: String::new(),
    };
    let set = |base: &str| ExecuteMsg::SetMetadata {
        minter: "tokenfactory".to_string(),
        metadata: DenomMetadata {
            base: base.to_string(),
            ..metadata.clone()
        },
    };
    assert!(call(&mut deps, FACTORY, set(NIBI)).is_err());
    assert!(call(&mut deps, ALICE, set("tf/a/gold")).is_err());
    call(&mut deps, FACTORY, set("tf/a/gold")).unwrap();
    let denom = "tf/a/gold".to_string();
    let found: Option<DenomMetadata> =
        ask(&deps, QueryMsg::Metadata { denom });
    assert_eq!(found, Some(metadata.clone()));
    let all: Vec<DenomMetadata> = ask(
        &deps,
        QueryMsg::AllMetadata {
            start_after: None,
            limit: None,
        },
    );
    assert_eq!(all, vec![metadata]);

    let page = |start_after| QueryMsg::Holders {
        denom: NIBI.to_string(),
        start_after,
        limit: Some(1),
    };
    let first: Vec<Holder> = ask(&deps, page(None));
    let second: Vec<Holder> = ask(&deps, page(Some(first[0].address.clone())));
    let third: Vec<Holder> = ask(&deps, page(Some(second[0].address.clone())));
    let seen: Vec<_> = first.iter().chain(&second).collect();
    assert_eq!(seen[0].address, address(ALICE));
    assert_eq!(seen[1].address, address(BOB));
    assert_eq!(seen[1].balance, coin(10, NIBI));
    assert_eq!(third, vec![]);

    let coins: Vec<Coin> = ask(
        &deps,
        QueryMsg::Balances {
            address: address(ALICE),
            start_after: Some(NIBI.to_string()),
            limit: None,
        },
    );
    assert_eq!(coins, vec![coin(50, "uusd")]);
}

/// A 64-bit linear congruential generator, so runs repeat exactly.
struct Random(u64);

impl Random {
    fn below(&mut self, limit: u64) -> u64 {
        self.0 = self
            .0
            .wrapping_mul(6_364_136_223_846_793_005)
            .wrapping_add(1_442_695_040_888_963_407);
        (self.0 >> 33) % limit
    }
}

/// Compares the contract with a model that keeps NIBI in wei, so a wrong
/// carry or borrow shows up as a different balance, not only a broken sum.
#[test]
fn random_operations_conserve_supply() {
    let one = u128::from(WEI_PER_UNIBI);
    let denoms = [NIBI, "tf/a/gold", "uusd"];
    for seed in 0..8 {
        let mut random = Random(seed);
        let mut deps = setup();
        // (account, denom) to amount, with NIBI in wei.
        let mut model = BTreeMap::<(u8, &str), u128>::from([
            ((ALICE, NIBI), 1000 * one),
            ((ALICE, "uusd"), 50),
            ((BOB, NIBI), 10 * one),
            ((CAROL, NIBI), 7),
        ]);
        let mut failed = 0;
        for _ in 0..500 {
            let from = 1 + random.below(3) as u8;
            let to = 1 + random.below(3) as u8;
            let denom = denoms[random.below(3) as usize];
            let amount = 1 + u128::from(random.below(300));
            let coins = vec![coin(amount, denom)];
            let unit = if denom == NIBI { one } else { 1 };
            let mut next = model.clone();
            let mut take = |account, denom, amount: u128, unit: u128| {
                let held = next.entry((account, denom)).or_default();
                // Coins cannot spend the wei remainder.
                let enough = *held / unit * unit >= amount;
                *held = held.saturating_sub(amount);
                enough
            };
            let (msg, valid) = match random.below(6) {
                0 | 1 => {
                    let valid = take(from, denom, amount * unit, unit);
                    *next.entry((to, denom)).or_default() += amount * unit;
                    (send(from, to, coins, vec![]), valid)
                }
                2 => {
                    let msg = SudoMsg::Mint {
                        minter: "tokenfactory".to_string(),
                        amount: vec![coin(amount, "tf/a/gold")],
                        to: Some(address(to)),
                    };
                    *next.entry((to, "tf/a/gold")).or_default() += amount;
                    (msg, true)
                }
                3 => {
                    let msg = SudoMsg::Burn {
                        minter: "tokenfactory".to_string(),
                        amount: vec![coin(amount, "tf/a/gold")],
                        from: Some(address(from)),
                        locked: vec![],
                    };
                    (msg, take(from, "tf/a/gold", amount, 1))
                }
                _ => {
                    let amount = match random.below(3) {
                        0 => u128::from(random.below(WEI_PER_UNIBI)),
                        1 => amount * one,
                        _ => amount * one - 1,
                    };
                    let back = u128::from(random.below(2)) * (amount / 3);
                    let valid = take(from, NIBI, amount, 1);
                    let credit = next.entry((to, NIBI)).or_default();
                    *credit += amount - back;
                    let changes = vec![
                        wei(from, amount, false),
                        wei(to, amount - back, true),
                    ];
                    (SudoMsg::ChangeWei { changes }, valid)
                }
            };
            let result = host(&mut deps, msg.clone());
            assert_eq!(result.is_ok(), valid, "{msg:?} {result:?}");
            if valid {
                model = next;
            } else {
                failed += 1;
            }
            for account in [ALICE, BOB, CAROL] {
                for denom in denoms {
                    let want = model.get(&(account, denom)).copied();
                    let got = if denom == NIBI {
                        let address = address(account);
                        ask(&deps, QueryMsg::WeiBalance { address })
                    } else {
                        balance_of(&deps, account, denom)
                    };
                    assert_eq!(got, Uint256::from(want.unwrap_or_default()));
                }
            }
        }
        assert!((20..400).contains(&failed), "{failed} operations failed");
    }
}
