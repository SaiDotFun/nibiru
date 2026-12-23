use std::collections::BTreeMap;

use nibiru_std::cw::{
    from_json,
    testing::{mock_env, mock_info},
    CosmosMsg, Uint128, Uint256,
};
use x_staking::types::ConsAddr;

use super::trace_test::{deps, serve_staking, validator, Deps};
use super::*;
use crate::coins::Coin;
use crate::state::{Config, HISTORICAL, STARTING_INFOS};

const DENOM: &str = "unibi";

fn dec(text: &str) -> Dec {
    text.parse().unwrap()
}

fn atomics(value: u64) -> Dec {
    Dec::from_atomics(&value.to_string()).unwrap()
}

fn coins(amount: u128) -> Vec<Coin> {
    vec![Coin {
        denom: DENOM.into(),
        amount: amount.into(),
    }]
}

fn dec_coins(amount: &str) -> DecCoins {
    DecCoins(vec![coins::DecCoin {
        denom: DENOM.into(),
        amount: dec(amount),
    }])
}

fn addr(tag: u8) -> AccAddr {
    AccAddr(vec![tag; 20])
}

fn val(tag: u8) -> ValAddr {
    ValAddr(vec![tag; 20])
}

/// A chain with this contract and a small staking model. Validators and
/// delegators are address tags.
struct Chain {
    deps: Deps,
    height: u64,
    vals: BTreeMap<u8, Validator>,
    dels: BTreeMap<(u8, u8), Dec>,
    received: DecCoins,
    paid: DecCoins,
}

impl Chain {
    fn new() -> Self {
        let mut deps = deps(addr(200));
        let msg = InstantiateMsg {
            config: Config {
                authority: addr(201),
                module_account: addr(200),
                base_denom: DENOM.into(),
            },
            params: Params {
                community_tax: dec("0.02"),
                withdraw_addr_enabled: true,
            },
            community_pool: DecCoins::default(),
        };
        let info = mock_info("creator", &[]);
        instantiate(deps.as_mut(), mock_env(), info, msg).unwrap();
        Self {
            deps,
            height: 1,
            vals: BTreeMap::new(),
            dels: BTreeMap::new(),
            received: DecCoins::default(),
            paid: DecCoins::default(),
        }
    }

    fn env(&self) -> Env {
        let mut env = mock_env();
        env.block.height = self.height;
        env
    }

    fn settle(&mut self, response: Response<HostMsg>) -> Response<HostMsg> {
        for sub in &response.messages {
            let CosmosMsg::Custom(msg) = &sub.msg else {
                panic!("unexpected message")
            };
            let (total, amount) = match msg {
                HostMsg::SendFromModule { amount, .. } => {
                    (&mut self.paid, amount)
                }
                HostMsg::SendFromCaller { amount, .. } => {
                    (&mut self.received, amount)
                }
            };
            *total = total.add(&DecCoins::from_coins(amount).unwrap()).unwrap();
        }
        response
    }

    fn execute(
        &mut self,
        sender: &AccAddr,
        msg: ExecuteMsg,
    ) -> StdResult<Response<HostMsg>> {
        let env = self.env();
        let info = mock_info(&sender.to_string(), &[]);
        let response = execute(self.deps.as_mut(), env, info, msg)?;
        Ok(self.settle(response))
    }

    fn hook(&mut self, hook: Hook) {
        let env = self.env();
        let msg = SudoMsg::Hook(hook);
        let response = sudo(self.deps.as_mut(), env, msg).unwrap();
        self.settle(response);
    }

    fn sync_staking(&mut self) {
        let delegations = self
            .dels
            .iter()
            .map(|((d, v), shares)| Delegation {
                delegator: addr(*d),
                validator: val(*v),
                shares: *shares,
            })
            .collect();
        let validators = self.vals.values().cloned().collect();
        serve_staking(&mut self.deps, validators, delegations);
    }

    fn query<T: DeserializeOwned>(&self, msg: QueryMsg) -> T {
        from_json(query(self.deps.as_ref(), self.env(), msg).unwrap()).unwrap()
    }

    fn stake(&self, v: u8) -> ValidatorStake {
        ValidatorStake::from(&self.vals[&v])
    }

    fn create(&mut self, v: u8, tokens: u128, rate: &str) {
        let new = validator(val(v), Uint128::zero(), Dec::ZERO, dec(rate));
        self.vals.insert(v, new);
        self.hook(Hook::AfterValidatorCreated {
            validator: val(v),
            consensus_pubkey: Binary::default(),
        });
        self.delegate(v, v, tokens);
    }

    fn before_modified(&mut self, d: u8, v: u8) {
        self.hook(Hook::BeforeDelegationSharesModified {
            delegator: addr(d),
            validator: self.stake(v),
            shares: self.dels[&(d, v)],
        });
    }

    fn after_modified(&mut self, d: u8, v: u8) {
        self.hook(Hook::AfterDelegationModified {
            delegator: addr(d),
            validator: self.stake(v),
            shares: self.dels[&(d, v)],
        });
    }

    fn delegate(&mut self, d: u8, v: u8, tokens: u128) {
        if self.dels.contains_key(&(d, v)) {
            self.before_modified(d, v);
        } else {
            self.hook(Hook::BeforeDelegationCreated {
                delegator: addr(d),
                validator: self.stake(v),
            });
        }
        let totals = self.vals.get_mut(&v).unwrap();
        let shares = totals.add_tokens(tokens.into()).unwrap();
        let held = self.dels.entry((d, v)).or_insert(Dec::ZERO);
        *held = held.add(shares).unwrap();
        self.after_modified(d, v);
    }

    /// Removes a part of a delegation. The last one removes the validator.
    fn undelegate(&mut self, d: u8, v: u8, part: Dec) {
        self.before_modified(d, v);
        let held = self.dels[&(d, v)];
        let shares = held.mul(part).unwrap();
        let left = held.sub(shares).unwrap();
        if left.is_zero() {
            self.dels.remove(&(d, v));
        } else {
            self.dels.insert((d, v), left);
            self.after_modified(d, v);
        }
        let totals = self.vals.get_mut(&v).unwrap();
        totals.remove_shares(shares).unwrap();
        if totals.delegator_shares.is_zero() {
            self.vals.remove(&v);
            self.hook(Hook::AfterValidatorRemoved {
                validator: val(v),
                cons_addr: ConsAddr(vec![v; 20]),
            });
        }
    }

    fn slash(&mut self, v: u8, fraction: &str) {
        let validator = self.stake(v);
        let tokens = Dec::from_int(validator.tokens);
        let burn = tokens.mul(dec(fraction)).unwrap().truncate_int().unwrap();
        let fraction = Dec::from_int(burn).quo_round_up(tokens).unwrap();
        self.hook(Hook::BeforeValidatorSlashed {
            validator,
            fraction,
        });
        self.vals.get_mut(&v).unwrap().tokens -= Uint128::try_from(burn).unwrap();
    }

    fn begin_block(
        &mut self,
        fees: Vec<Coin>,
        powers: &[(u8, u64)],
    ) -> Response<HostMsg> {
        self.height += 1;
        self.sync_staking();
        self.received = self
            .received
            .add(&DecCoins::from_coins(&fees).unwrap())
            .unwrap();
        let votes = powers
            .iter()
            .map(|(v, power)| Vote {
                validator: ConsAddr(vec![*v; 20]),
                power: *power,
            })
            .collect();
        let env = self.env();
        let msg = SudoMsg::BeginBlock { fees, votes };
        sudo(self.deps.as_mut(), env, msg).unwrap()
    }

    /// Gives a validator exact rewards, without the community tax.
    fn reward(&mut self, v: u8, amount: u128) {
        let share = rewards::Share {
            validator: val(v),
            commission_rate: self.vals[&v].commission.commission_rates.rate,
            power: 1,
        };
        let fees = DecCoins::from_coins(&coins(amount)).unwrap();
        self.received = self.received.add(&fees).unwrap();
        PARAMS
            .update(&mut self.deps.storage, |mut params| -> StdResult<_> {
                params.community_tax = Dec::ZERO;
                Ok(params)
            })
            .unwrap();
        let storage = &mut self.deps.storage;
        rewards::allocate(storage, &fees, vec![share]).unwrap();
    }

    fn withdraw(&mut self, d: u8, v: u8) -> StdResult<Vec<Coin>> {
        self.sync_staking();
        let msg = ExecuteMsg::WithdrawDelegatorReward { validator: val(v) };
        let response = self.execute(&addr(d), msg)?;
        from_json(response.data.unwrap())
    }

    fn withdraw_commission(&mut self, v: u8) -> StdResult<Vec<Coin>> {
        let msg = ExecuteMsg::WithdrawValidatorCommission {};
        from_json(self.execute(&addr(v), msg)?.data.unwrap())
    }

    fn pending(&mut self, d: u8, v: u8) -> DecCoins {
        self.sync_staking();
        self.query(QueryMsg::DelegationRewards {
            delegator: addr(d),
            validator: val(v),
        })
    }

    fn record(&self, v: u8) -> state::ValidatorRewards {
        self.query(QueryMsg::ValidatorRewards { validator: val(v) })
    }

    fn pool(&self) -> DecCoins {
        self.query(QueryMsg::CommunityPool {})
    }

    fn references(&self) -> u32 {
        HISTORICAL
            .range(&self.deps.storage, None, None, Order::Ascending)
            .map(|entry| entry.unwrap().1.references)
            .sum()
    }

    /// Everything received is either paid out or still held, exactly.
    fn assert_conserved(&self) {
        let holdings: DecCoins = self.query(QueryMsg::Holdings {});
        assert_eq!(self.paid.add(&holdings).unwrap(), self.received);
    }
}

#[test]
fn coins_use_all_256_bits() {
    let max = vec![Coin {
        denom: DENOM.into(),
        amount: Uint256::MAX,
    }];
    let decimal = DecCoins::from_coins(&max).unwrap();
    assert_eq!(decimal.truncate().unwrap(), (max, DecCoins::default()));
    assert!(decimal.add(&decimal).is_err());
    assert!(DecCoins::default().sub(&decimal).is_err());
}

#[test]
fn rejects_unsorted_duplicate_and_zero_coins() {
    let coin = |denom: &str, amount: u128| Coin {
        denom: denom.into(),
        amount: amount.into(),
    };
    for bad in [
        vec![coin("b", 1), coin("a", 1)],
        vec![coin("a", 1), coin("a", 1)],
        vec![coin("a", 0)],
        vec![coin("", 1)],
    ] {
        assert!(DecCoins::from_coins(&bad).is_err());
    }
}

// TestAllocateTokensToValidatorWithCommission, TestAllocateTokensToManyValidators
#[test]
fn allocates_by_power_with_commission_and_tax() {
    let mut chain = Chain::new();
    chain.create(1, 100, "0.5");
    chain.create(2, 100, "0");
    let response = chain.begin_block(coins(100), &[(1, 100), (2, 100)]);

    let first = chain.record(1);
    assert_eq!(first.outstanding, dec_coins("49"));
    assert_eq!(first.commission, dec_coins("24.5"));
    assert_eq!(first.current, dec_coins("24.5"));
    let second = chain.record(2);
    assert_eq!(second.outstanding, dec_coins("49"));
    assert!(second.commission.is_empty());
    assert_eq!(second.current, dec_coins("49"));
    assert_eq!(chain.pool(), dec_coins("2"));

    // No commission leaves out the amount, which the host would reject.
    let names: Vec<_> = response.events.iter().map(|e| e.ty.as_str()).collect();
    assert_eq!(names, ["commission", "rewards", "commission", "rewards"]);
    assert_eq!(response.events[2].attributes.len(), 1);
    chain.assert_conserved();
}

// TestAllocateTokensTruncation
#[test]
fn allocation_remainders_go_to_the_pool() {
    let mut chain = Chain::new();
    for v in 1..=3 {
        chain.create(v, 100, "0.1");
    }
    chain.begin_block(coins(634195840), &[(1, 11), (2, 10), (3, 10)]);
    chain.assert_conserved();

    // Without voting power everything goes to the pool.
    let before = chain.pool();
    chain.begin_block(coins(7), &[]);
    assert_eq!(chain.pool(), before.add(&dec_coins("7")).unwrap());
    chain.assert_conserved();
}

// TestCalculateRewardsBasic
#[test]
fn splits_rewards_between_commission_and_delegation() {
    let mut chain = Chain::new();
    chain.create(1, 1000, "0.5");
    assert_eq!(chain.references(), 2);
    chain.height += 1;
    assert!(chain.pending(1, 1).is_empty());
    chain.reward(1, 10);
    assert_eq!(chain.pending(1, 1), dec_coins("5"));
    assert_eq!(chain.record(1).commission, dec_coins("5"));
}

// TestCalculateRewardsAfterSlash
#[test]
fn rewards_after_a_slash() {
    let mut chain = Chain::new();
    chain.create(1, 100_000_000, "0.5");
    chain.height += 4;
    chain.slash(1, "0.5");
    chain.height += 3;
    chain.reward(1, 10_000_000);
    assert_eq!(chain.pending(1, 1), dec_coins("5000000"));
    assert_eq!(chain.record(1).commission, dec_coins("5000000"));
}

// TestCalculateRewardsAfterManySlashes
#[test]
fn rewards_across_slashes_at_different_heights() {
    let mut chain = Chain::new();
    chain.create(1, 100_000_000, "0.5");
    chain.height += 4;
    chain.slash(1, "0.5");
    chain.height += 3;
    chain.reward(1, 10_000_000);
    chain.slash(1, "0.2");
    chain.height += 3;
    chain.reward(1, 10_000_000);
    assert_eq!(chain.pending(1, 1), dec_coins("10000000"));
    assert_eq!(chain.record(1).commission, dec_coins("10000000"));
}

// TestCalculateRewardsAfterManySlashesInSameBlock
#[test]
fn rewards_across_slashes_in_one_block() {
    let mut chain = Chain::new();
    chain.create(1, 100, "0.5");
    chain.height += 4;
    chain.reward(1, 10_000_000);
    chain.slash(1, "0.5");
    chain.slash(1, "0.5");
    chain.height += 3;
    chain.reward(1, 10_000_000);
    assert_eq!(chain.pending(1, 1), dec_coins("10000000"));

    let slashes: Vec<Slash> = chain.query(QueryMsg::ValidatorSlashes {
        validator: val(1),
        start_after: None,
        limit: None,
    });
    assert_eq!(slashes.len(), 2);
    assert_eq!(slashes[0].height, slashes[1].height);
    let rest: Vec<Slash> = chain.query(QueryMsg::ValidatorSlashes {
        validator: val(1),
        start_after: Some((slashes[0].height, slashes[0].period)),
        limit: Some(5),
    });
    assert_eq!(rest, slashes[1..]);
}

// TestCalculateRewardsMultiDelegator
#[test]
fn a_later_delegation_earns_only_later_rewards() {
    let mut chain = Chain::new();
    chain.create(1, 100, "0.5");
    chain.height += 1;
    chain.reward(1, 20);
    chain.delegate(2, 1, 100);
    chain.height += 1;
    chain.reward(1, 20);
    assert_eq!(chain.pending(1, 1), dec_coins("15"));
    assert_eq!(chain.pending(2, 1), dec_coins("5"));
    assert_eq!(chain.record(1).commission, dec_coins("20"));
}

// TestCalculateRewardsMultiDelegatorMultiSlash
#[test]
fn slashes_between_two_delegations() {
    let mut chain = Chain::new();
    chain.create(1, 100_000_000, "0.5");
    chain.height += 1;
    chain.reward(1, 30_000_000);
    chain.height += 3;
    chain.slash(1, "0.5");
    chain.height += 3;
    chain.delegate(2, 1, 100_000_000);
    chain.height += 1;
    chain.reward(1, 30_000_000);
    chain.height += 3;
    chain.slash(1, "0.5");
    chain.height += 3;
    assert_eq!(chain.pending(1, 1), dec_coins("20000000"));
    assert_eq!(chain.pending(2, 1), dec_coins("10000000"));
    assert_eq!(chain.record(1).commission, dec_coins("30000000"));
}

// TestWithdrawDelegationRewardsBasic, TestCalculateRewardsMultiDelegatorMultWithdraw
#[test]
fn repeated_withdrawals_by_two_delegators() {
    let mut chain = Chain::new();
    chain.create(1, 100, "0.5");
    chain.height += 1;
    chain.reward(1, 20);
    assert_eq!(chain.references(), 2);
    chain.delegate(2, 1, 100);
    assert_eq!(chain.references(), 3);
    chain.height += 1;
    chain.reward(1, 20);
    assert_eq!(chain.withdraw(1, 1).unwrap(), coins(15));
    assert_eq!(chain.withdraw(2, 1).unwrap(), coins(5));
    assert_eq!(chain.references(), 3);
    assert_eq!(chain.withdraw_commission(1).unwrap(), coins(20));
    assert!(chain.pending(1, 1).is_empty());
    assert!(chain.pending(2, 1).is_empty());
    assert!(chain.record(1).commission.is_empty());

    chain.height += 1;
    chain.reward(1, 20);
    assert_eq!(chain.withdraw(1, 1).unwrap(), coins(5));
    assert!(chain.pending(1, 1).is_empty());
    assert_eq!(chain.pending(2, 1), dec_coins("5"));
    assert_eq!(chain.record(1).commission, dec_coins("10"));

    chain.height += 1;
    chain.reward(1, 20);
    assert_eq!(chain.withdraw_commission(1).unwrap(), coins(20));
    assert_eq!(chain.pending(1, 1), dec_coins("5"));
    assert_eq!(chain.pending(2, 1), dec_coins("10"));
    chain.assert_conserved();
}

// Test100PercentCommissionReward
#[test]
fn full_commission_pays_delegators_a_zero_coin() {
    let mut chain = Chain::new();
    chain.create(1, 100, "1");
    for _ in 0..4 {
        chain.height += 1;
        chain.reward(1, 20);
    }
    chain.sync_staking();
    let msg = ExecuteMsg::WithdrawDelegatorReward { validator: val(1) };
    let response = chain.execute(&addr(1), msg).unwrap();
    assert!(response.messages.is_empty());
    let event = response.events.last().unwrap();
    assert_eq!(event.ty, "withdraw_rewards");
    assert_eq!(event.attributes[0].value, "0unibi");
}

// TestSetWithdrawAddr
#[test]
fn withdraw_address_needs_permission_and_an_open_recipient() {
    let mut chain = Chain::new();
    let set = |to: u8| ExecuteMsg::SetWithdrawAddress {
        withdraw_address: addr(to),
    };
    let params = |enabled| ExecuteMsg::UpdateParams {
        params: Params {
            community_tax: dec("0.02"),
            withdraw_addr_enabled: enabled,
        },
    };
    chain.execute(&addr(201), params(false)).unwrap();
    assert!(chain.execute(&addr(1), set(9)).is_err());
    chain.execute(&addr(201), params(true)).unwrap();
    chain.execute(&addr(1), set(9)).unwrap();
    assert!(chain.execute(&addr(1), set(200)).is_err());
    let to: AccAddr =
        chain.query(QueryMsg::WithdrawAddress { delegator: addr(1) });
    assert_eq!(to, addr(9));
    // The validator's commission follows its operator account's address.
    chain.create(1, 100, "1");
    chain.reward(1, 3);
    let msg = ExecuteMsg::WithdrawValidatorCommission {};
    let response = chain.execute(&addr(1), msg).unwrap();
    let CosmosMsg::Custom(HostMsg::SendFromModule { to, .. }) =
        &response.messages[0].msg
    else {
        panic!("no payment")
    };
    assert_eq!(*to, addr(9));
}

// TestWithdrawValidatorCommission, TestGetTotalRewards
#[test]
fn commission_keeps_its_fraction() {
    let mut chain = Chain::new();
    chain.create(1, 100, "0.25");
    chain.reward(1, 5);
    assert_eq!(chain.record(1).commission, dec_coins("1.25"));
    assert_eq!(chain.withdraw_commission(1).unwrap(), coins(1));
    assert_eq!(chain.record(1).commission, dec_coins("0.25"));
    assert_eq!(chain.record(1).outstanding, dec_coins("4"));
    // A fraction alone is still a valid, empty withdrawal.
    assert!(chain.withdraw_commission(1).unwrap().is_empty());
    assert!(chain.withdraw_commission(2).is_err());
    chain.assert_conserved();
}

// TestFundCommunityPool
#[test]
fn community_pool_funding_and_spending() {
    let mut chain = Chain::new();
    let fund = ExecuteMsg::FundCommunityPool { amount: coins(100) };
    let response = chain.execute(&addr(1), fund).unwrap();
    assert_eq!(
        response.messages[0].msg,
        CosmosMsg::Custom(HostMsg::SendFromCaller {
            from: addr(1),
            to: addr(200),
            amount: coins(100),
        })
    );
    let env = chain.env();
    let msg = SudoMsg::CommunityPoolFunded { amount: coins(5) };
    sudo(chain.deps.as_mut(), env, msg).unwrap();
    assert_eq!(chain.pool(), dec_coins("105"));

    let spend = |amount| ExecuteMsg::CommunityPoolSpend {
        recipient: addr(2),
        amount: coins(amount),
    };
    assert!(chain.execute(&addr(1), spend(5)).is_err());
    assert!(chain.execute(&addr(201), spend(106)).is_err());
    chain.execute(&addr(201), spend(105)).unwrap();
    assert!(chain.pool().is_empty());
}

// TestParams
#[test]
fn params_need_authority_and_a_valid_tax() {
    let mut chain = Chain::new();
    for (sender, tax, ok) in [
        (201, "2", false),
        (201, "-0.2", false),
        (1, "0.02", false),
        (201, "0.03", true),
        (201, "1", true),
    ] {
        let params = Params {
            community_tax: dec(tax),
            withdraw_addr_enabled: true,
        };
        let before: Params = chain.query(QueryMsg::Params {});
        let msg = ExecuteMsg::UpdateParams {
            params: params.clone(),
        };
        assert_eq!(chain.execute(&addr(sender), msg).is_ok(), ok, "{tax}");
        let after: Params = chain.query(QueryMsg::Params {});
        assert_eq!(after, if ok { params } else { before });
    }
}

#[test]
fn calls_carry_no_funds() {
    let mut chain = Chain::new();
    let funds = nibiru_std::cw::coins(1, DENOM);
    let info = mock_info(&addr(1).to_string(), &funds);
    let msg = ExecuteMsg::FundCommunityPool { amount: coins(1) };
    assert!(execute(chain.deps.as_mut(), mock_env(), info, msg).is_err());
}

#[test]
fn total_rewards_cover_every_delegation() {
    let mut chain = Chain::new();
    for v in 1..=5 {
        chain.create(v, 100, "0");
        chain.delegate(9, v, 100);
    }
    chain.height += 1;
    for v in 1..=5 {
        chain.reward(v, 20);
    }
    chain.sync_staking();
    let query = QueryMsg::DelegationTotalRewards { delegator: addr(9) };
    let response: DelegationTotalRewardsResponse = chain.query(query);
    let validators: Vec<_> =
        response.rewards.into_iter().map(|r| r.validator).collect();
    assert_eq!(validators, (1..=5).map(val).collect::<Vec<_>>());
    assert_eq!(response.total, dec_coins("50"));
    // Validators and delegations that staking does not know are errors.
    assert!(chain.withdraw(9, 6).is_err());
    assert!(chain.withdraw(8, 1).is_err());
}

#[test]
fn random_sequences_conserve_every_coin() {
    for seed in 1..=8u64 {
        let mut state = seed.wrapping_mul(0x9e3779b97f4a7c15);
        // xorshift64
        let mut random = move |below: u64| {
            state ^= state << 13;
            state ^= state >> 7;
            state ^= state << 17;
            state % below
        };
        let mut chain = Chain::new();
        for v in 1..=3 {
            let rate = atomics(random(1_000_000_000_000_000_000));
            let rate = rate.to_string();
            chain.create(v, 1 + u128::from(random(1 << 40)), &rate);
        }
        for _ in 0..250 {
            let live: Vec<u8> = chain.vals.keys().copied().collect();
            if live.is_empty() {
                break;
            }
            let v = live[random(live.len() as u64) as usize];
            let d = 1 + random(6) as u8;
            let delegated = chain.dels.contains_key(&(d, v));
            match random(10) {
                0..=3 => {
                    let mut fees = coins(1 + u128::from(random(1 << 45)));
                    fees[0].denom = "aaa".into();
                    fees.extend(coins(1 + u128::from(random(1 << 20))));
                    let powers: Vec<_> =
                        live.iter().map(|v| (*v, random(1000))).collect();
                    chain.begin_block(fees, &powers);
                }
                4 | 5 if !chain.vals[&v].tokens.is_zero() => {
                    chain.delegate(d, v, 1 + u128::from(random(1 << 42)));
                }
                6 if delegated => {
                    let part = atomics(random(1_000_000_000_000_000_001));
                    chain.undelegate(d, v, part);
                }
                7 if !chain.vals[&v].tokens.is_zero() => {
                    let part = atomics(random(300_000_000_000_000_000));
                    chain.slash(v, &part.to_string());
                }
                8 if delegated => {
                    chain.withdraw(d, v).unwrap();
                }
                9 => {
                    // Fails when the commission is zero, and changes nothing.
                    let _ = chain.withdraw_commission(v);
                }
                _ => continue,
            }
            chain.assert_conserved();
            let slashes = SLASHES
                .keys(&chain.deps.storage, None, None, Order::Ascending)
                .count();
            // Each validator, delegation and slash holds one reference.
            let expected = chain.vals.len() + chain.dels.len() + slashes;
            assert_eq!(chain.references() as usize, expected);
        }

        // When everyone leaves, only the community pool holds coins.
        chain.height += 1;
        for (d, v) in chain.dels.clone().into_keys() {
            chain.undelegate(d, v, Dec::ONE);
        }
        chain.assert_conserved();
        let holdings: DecCoins = chain.query(QueryMsg::Holdings {});
        assert_eq!(holdings, chain.pool());
        let storage = &chain.deps.storage;
        assert!(VALIDATORS.is_empty(storage));
        assert!(HISTORICAL.is_empty(storage));
        assert!(STARTING_INFOS.is_empty(storage));
        assert!(SLASHES.is_empty(storage));
    }
}
