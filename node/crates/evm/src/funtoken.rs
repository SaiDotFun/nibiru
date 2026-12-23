//! The FunToken precompile at `0x800`: a port of `evm/precompile/funtoken.go`.
//!
//! It moves value between bank coins and their ERC-20s. Gas is the store gas
//! of its own reads and writes, priced as in Go, so the order of store
//! operations is part of the behavior.

use crate::abi::{self, Type, Value};
use crate::address::{parse_bech32, parse_hex};
use crate::exec::{Evm, MessageError};
use crate::journal::{EVM_MODULE, EVM_READONLY};
use crate::layout::{self, EVM};
use crate::method::{self, take, Context, Fail, Method, Naming, Outcome, Run};
use crate::precompile::{
    Precompile, PrecompileCall, PrecompileOutput, FUNTOKEN,
};
use crate::text;
use nibiru_node_fees::{
    self as fees, bech32_address, check_recipient, check_send_enabled,
    validate_denom, Accounts, Bank, Coin,
};
use nibiru_node_store::store_key;
use nibiru_node_types::{GasMeter, KvRead, Result};
use prost::Message;
use revm::primitives::{Address, U256};

const CALL_GAS: u64 = 200_000;
const QUERY_GAS: u64 = 100_000;

pub struct FunToken;

/// `eth.evm.v1.FunToken`. The proto file calls the address a string, but its
/// Go type stores 20 raw bytes.
#[derive(Clone, PartialEq, Message)]
struct Mapping {
    #[prost(bytes = "vec", tag = "1")]
    erc20: Vec<u8>,
    #[prost(string, tag = "2")]
    denom: String,
    #[prost(bool, tag = "3")]
    from_coin: bool,
}

impl Mapping {
    fn erc20(&self) -> Result<Address> {
        Address::try_from(self.erc20.as_slice())
            .map_err(|_| layout::corrupt("FunToken"))
    }
}

impl Precompile for FunToken {
    fn address(&self) -> Address {
        FUNTOKEN
    }

    fn run(
        &self,
        evm: &mut Evm<'_>,
        call: &PrecompileCall,
    ) -> Result<PrecompileOutput> {
        use Type::{Address as A, String as S, Uint as U};
        let methods: [Method<Self>; 7] = [
            Method {
                signature: "sendToBank(address,uint256,string)",
                args: &[A, U, S],
                mutates: true,
                run: |r, a| r.send_to_bank(a),
            },
            Method {
                signature: "sendToEvm(string,uint256,string)",
                args: &[S, U, S],
                mutates: true,
                run: |r, a| r.send_to_evm(a),
            },
            Method {
                signature: "bankMsgSend(string,string,uint256)",
                args: &[S, S, U],
                mutates: true,
                run: |r, a| r.bank_msg_send(a),
            },
            Method {
                signature: "balance(address,address)",
                args: &[A, A],
                mutates: false,
                run: |r, a| r.balance(a),
            },
            Method {
                signature: "bankBalance(address,string)",
                args: &[A, S],
                mutates: false,
                run: |r, a| r.bank_balance(a),
            },
            Method {
                signature: "whoAmI(string)",
                args: &[S],
                mutates: false,
                run: |r, a| r.who_am_i(a),
            },
            Method {
                signature: "getErc20Address(string)",
                args: &[S],
                mutates: false,
                run: |r, a| r.erc20_address(a),
            },
        ];
        method::run(
            evm,
            call,
            self,
            FUNTOKEN,
            "precompileFunToken",
            Naming::Queries,
            &methods,
        )
    }
}

/// `evm.ParseBech32Addr`: 20 or 32 bytes, as hex or bech32.
fn parse_address(text: &str) -> std::result::Result<Vec<u8>, String> {
    if let Some(a) = parse_hex(text) {
        return Ok(a.to_vec());
    }
    parse_bech32(text)
        .ok()
        .filter(|a| matches!(a.len(), 20 | 32))
        .ok_or_else(|| "invalid EVM or Nibiru address".into())
}

impl<'e> Run<'_, 'e, FunToken> {
    fn bank(&self) -> &'e dyn Bank {
        self.evm.ctx.journaled_state.bank
    }

    /// `ResolveEVMAddr`.
    fn evm_address(&mut self, addr: &[u8]) -> Outcome<Address> {
        if addr.len() == 20 {
            return Ok(Address::from_slice(addr));
        }
        if addr.len() != 32 {
            return Err(Fail::Reason(format!(
                "invalid address length: {}",
                addr.len()
            )));
        }
        let missing =
            || Fail::Reason("Wasm address has no registered EVM alias".into());
        let invalid = || Fail::Reason("invalid Wasm alias registry".into());
        let registry = self
            .evm
            .ctx
            .journaled_state
            .alias_registry
            .clone()
            .ok_or_else(missing)?;
        let kv = self.kv();
        let record = kv
            .get(&layout::alias_key(&registry, 1, addr))?
            .unwrap_or_default();
        match record.len() {
            0 => return Err(missing()),
            28 => {}
            _ => return Err(invalid()),
        }
        let alias = Address::from_slice(&record[..20]);
        let back = kv.get(&layout::alias_key(&registry, 2, &alias[..]))?;
        if alias.is_zero() || back.as_deref() != Some(addr) {
            return Err(invalid());
        }
        Ok(alias)
    }

    /// Mappings from one of the two indexes, 6 by ERC-20 and 7 by denom.
    fn mappings(&mut self, index: u8, key: &[u8]) -> Outcome<Vec<Mapping>> {
        let start = store_key(EVM, &[&[index], key].concat());
        let mut end = start.clone();
        // The key never ends in 0xff bytes only, because it starts with a name.
        while let Some(last) = end.pop() {
            if last < 0xff {
                end.push(last + 1);
                break;
            }
        }
        let kv = self.kv();
        let ids = kv
            .range(Some(&start), Some(&end), false)?
            .map(|r| Ok(r?.0[start.len()..].to_vec()))
            .collect::<Result<Vec<_>>>()?;
        ids.iter()
            .map(|id| {
                let raw = kv
                    .get(&store_key(EVM, &[&[5], id.as_slice()].concat()))?
                    .ok_or_else(|| layout::corrupt("FunToken index"))?;
                Mapping::decode(raw.as_slice())
                    .map_err(|_| Fail::Node(layout::corrupt("FunToken")))
            })
            .collect()
    }

    fn by_denom(&mut self, denom: &str) -> Outcome<Vec<Mapping>> {
        let mut key = text::to_bytes(denom);
        if let Some(i) = key.iter().position(|b| *b == 0) {
            // Go's key encoder panics.
            return Err(Fail::Silent(format!(
                "unexpected panic in precompile: invalid StringKey: invalid null character at index {i}: {denom}"
            )));
        }
        key.push(0);
        self.mappings(7, &key)
    }

    /// Calls a token contract. The caller of the precompile does not pay for
    /// this gas, but its remaining gas limits the call.
    fn contract(
        &mut self,
        from: Address,
        to: Address,
        data: Vec<u8>,
        cap: u64,
    ) -> Outcome<Vec<u8>> {
        let left = self.gas.limit().saturating_sub(self.gas.used());
        let limit = (left - left / 64).min(cap);
        self.keep_module_account()?;
        let receipt = self.evm.call(from, to, data.into(), limit).map_err(
            |e| match e {
                MessageError::Node(e) => Fail::Node(e),
                e => Fail::Reason(e.to_string()),
            },
        )?;
        let e = &receipt.vm_error;
        Err(Fail::Reason(if e.is_empty() {
            return Ok(receipt.output.to_vec());
        } else if e.contains("out of gas") {
            format!("VMError: {e}: gas required exceeds gas limit ({limit})")
        } else if e == "execution reverted" {
            format!("VMError: {}", abi::describe_revert(&receipt.output))
        } else {
            format!("VMError: {e}")
        }))
    }

    fn unpack(t: Type, output: &[u8]) -> Outcome<Value> {
        if !output.len().is_multiple_of(32) {
            return Err(Fail::Reason(format!(
                "abi: improperly formatted output: {} - Bytes: {}",
                text::quote(&text::from_bytes(output)),
                format!("{output:?}").replace(',', "")
            )));
        }
        Ok(take::<1>(abi::decode(&[t], output)?)
            .into_iter()
            .next()
            .expect("one value"))
    }

    fn balance_of(&mut self, erc20: Address, who: Address) -> Outcome<U256> {
        let data = abi::call("balanceOf(address)", &[abi::addr(who)]);
        let output = self.contract(EVM_READONLY, erc20, data, QUERY_GAS)?;
        Ok(Self::unpack(Type::Uint, &output)?.uint())
    }

    /// Transfers and returns what the recipient gained, which a token with
    /// fees makes less than `amount`.
    fn transfer(
        &mut self,
        erc20: Address,
        from: Address,
        to: Address,
        amount: U256,
    ) -> Outcome<U256> {
        let prefix = || "failed to retrieve recipient balance".to_string();
        let before = self.balance_of(erc20, to).context(prefix)?;
        let data =
            abi::call("transfer(address,uint256)", &[abi::addr(to), amount]);
        let output = self.contract(from, erc20, data, CALL_GAS)?;
        if !matches!(Self::unpack(Type::Bool, &output)?, Value::Bool(true)) {
            return Err(Fail::Reason(
                "transfer executed but returned success=false".into(),
            ));
        }
        let after = self.balance_of(erc20, to).context(prefix)?;
        if after <= before {
            let change = if after == before {
                "0".into()
            } else {
                format!("-{}", before - after)
            };
            return Err(Fail::Reason(format!(
                "amount of ERC20 tokens received MUST be positive: the balance of recipient {to} would've changed by {change} for token {erc20}"
            )));
        }
        Ok(after - before)
    }

    /// Reads the evm module's account, as Go does before it mints, burns or
    /// pays into the module.
    fn module_account(&mut self) -> Outcome<()> {
        self.bank_step(|kv| {
            Accounts::ensure_module(kv, "evm", &["minter", "burner"])
        })?;
        Ok(())
    }

    fn mint(&mut self, coins: &[Coin]) -> Outcome<()> {
        self.module_account()?;
        let bank = self.bank();
        let events =
            self.bank_step(|kv| bank.mint(kv, &EVM_MODULE[..], coins))?;
        self.emit(events);
        Ok(())
    }

    fn burn(&mut self, coins: &[Coin]) -> Outcome<()> {
        self.module_account()?;
        let bank = self.bank();
        let events =
            self.bank_step(|kv| bank.burn(kv, &EVM_MODULE[..], coins))?;
        self.emit(events);
        Ok(())
    }

    fn send(&mut self, from: &[u8], to: &[u8], coins: &[Coin]) -> Outcome<()> {
        let bank = self.bank();
        let events = self.bank_step(|kv| bank.send(kv, from, to, coins))?;
        self.emit(events);
        Ok(())
    }

    fn send_to_bank(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [erc20, amount, to] = take(args);
        let (erc20, amount, to) = (erc20.address(), amount.uint(), to.string());
        let caller = self.call.true_caller;
        let recipient = parse_address(&to)
            .context(|| format!("recipient address invalid ({to})"))?;
        let recipient = self.bank_address(&recipient)?;
        let mut found = self.mappings(6, &erc20[..])?;
        let (Some(mapping), true) = (found.pop(), found.is_empty()) else {
            return Err(Fail::Reason(format!(
                "no FunToken mapping exists for ERC20 \"{erc20}\""
            )));
        };
        if amount.is_zero() {
            return Err(Fail::Reason("transfer amount must be positive".into()));
        }
        let got = self.transfer(erc20, caller, EVM_MODULE, amount).context(|| {
            format!("error in ERC20.transfer from caller to EVM account: from {caller}, erc20 {erc20}, amount: {amount}")
        })?;
        let coins = [Coin::new(mapping.denom, got)];
        if mapping.from_coin {
            // The chain minted these tokens for escrowed coins.
            let data = abi::call("burn(uint256)", &[got]);
            self.contract(EVM_MODULE, erc20, data, CALL_GAS)
                .context(|| "ERC20.Burn".into())?;
        } else {
            self.mint(&coins).context(|| {
                format!("mint failed for module \"evm\" ({EVM_MODULE}): contract caller {caller}")
            })?;
        }
        check_recipient(&recipient, &bech32_address(&recipient))
            .map_err(Fail::from)
            .and_then(|()| self.send(&EVM_MODULE[..], &recipient, &coins))
            .context(|| {
                format!("send failed for module \"evm\" ({EVM_MODULE}): contract caller {caller}")
            })?;
        Ok(abi::uint(got))
    }

    fn send_to_evm(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [denom, amount, to] = take(args);
        let (denom, amount, to) = (denom.string(), amount.uint(), to.string());
        let mapping =
            self.by_denom(&denom)?.into_iter().next().ok_or_else(|| {
                Fail::Reason(format!(
                    "no funtoken found for bank denom \"{denom}\""
                ))
            })?;
        if amount.is_zero() {
            return Err(Fail::Reason("transfer amount must be positive".into()));
        }
        let recipient =
            parse_address(&to).context(|| "recipient address invalid".into())?;
        let recipient = self.evm_address(&recipient)?;
        let (erc20, caller) = (mapping.erc20()?, self.call.true_caller);
        let coins = [Coin::new(mapping.denom, amount)];
        self.module_account()?;
        self.send(&caller[..], &EVM_MODULE[..], &coins)
            .context(|| "failed to send coins to module".into())?;
        if mapping.from_coin {
            let data = abi::call(
                "mint(address,uint256)",
                &[abi::addr(recipient), amount],
            );
            self.contract(EVM_MODULE, erc20, data, CALL_GAS)
                .context(|| "mint erc20 error".into())?;
            return Ok(abi::uint(amount));
        }
        let got = self
            .transfer(erc20, EVM_MODULE, recipient, amount)
            .context(|| "erc20.transfer from module to user".into())?;
        self.burn(&coins)
            .context(|| "failed to burn coins".into())?;
        Ok(abi::uint(got))
    }

    fn bank_msg_send(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [to, denom, amount] = take(args);
        let (to, denom, amount) = (to.string(), denom.string(), amount.uint());
        let to = parse_address(&to)?;
        let to = self.bank_address(&to)?;
        validate_denom(&denom).map_err(|e| {
            Fail::Silent(format!("unexpected panic in precompile: {e}"))
        })?;
        if amount.is_zero() {
            return Err(fees::sdk::invalid_coins("").into());
        }
        let caller = self.call.true_caller;
        let coins = [Coin::new(denom, amount)];
        check_send_enabled(&self.kv(), &coins)
            .and_then(|()| check_recipient(&to, &bech32_address(&to)))
            .map_err(Fail::from)
            .and_then(|()| self.send(&caller[..], &to, &coins))
            .context(|| "bankMsgSend".into())?;
        Ok(abi::uint(U256::ONE))
    }

    fn balance(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [who, token] = take(args);
        let (who, token) = (who.address(), token.address());
        let invalid = || "invalid method args".to_string();
        let account = self.bank_address(&who[..]).context(invalid)?;
        // Go looks for a denom with the address as its name first.
        let mut found = self.by_denom(&token.to_string())?;
        if found.is_empty() {
            found = self.mappings(6, &token[..])?;
        }
        let mapping = found.into_iter().next().ok_or_else(|| {
            Fail::Reason(format!(
                "{}: rpc error: code = NotFound desc = token mapping not found for {token}",
                invalid()
            ))
        })?;
        let erc20 = mapping.erc20()?;
        let tokens = self.balance_of(erc20, who)?;
        let bank = self.bank();
        let coins = bank.balance(&self.kv(), &account, &mapping.denom)?;
        Ok(abi::encode(
            &[Some(tokens), Some(coins), None, None],
            &[
                abi::pair_tail(erc20, &mapping.denom),
                abi::pair_tail(who, &bech32_address(&account)),
            ],
        ))
    }

    fn bank_balance(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [who, denom] = take(args);
        let (who, denom) = (who.address(), denom.string());
        let invalid = || "invalid method args".to_string();
        let account = self.bank_address(&who[..]).context(invalid)?;
        validate_denom(&denom).context(invalid)?;
        let bank = self.bank();
        let coins = bank.balance(&self.kv(), &account, &denom)?;
        let owner = abi::pair_tail(who, &bech32_address(&account));
        Ok(abi::encode(&[Some(coins), None], &[owner]))
    }

    fn who_am_i(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [who] = take(args);
        let who = who.string();
        let invalid = || "invalid method args".to_string();
        let given = match parse_hex(&who) {
            Some(a) => a.to_vec(),
            None => parse_bech32(&who).map_err(|e| {
                format!(
                    "{}: could not parse address as Nibiru Bech32 or Ethereum hexadecimal: {{ given: {}, Ethereum error: address '{who}' is not a valid ethereum hex address: invalid address, bech32 error: {e} }}",
                    invalid(),
                    text::quote(&who),
                )
            })?,
        };
        let evm = self.evm_address(&given).context(invalid)?;
        let account = self.bank_address(&given).context(invalid)?;
        Ok(abi::encode(
            &[None],
            &[abi::pair_tail(evm, &bech32_address(&account))],
        ))
    }

    fn erc20_address(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [denom] = take(args);
        let denom = denom.string();
        if validate_denom(&denom).is_err() {
            check_factory_denom(&denom).context(|| {
                "invalid method args: invalid bank denomination format".into()
            })?;
        }
        let found = self.by_denom(&denom)?;
        match found.as_slice() {
            [m] => Ok(abi::uint(abi::addr(m.erc20()?))),
            [] => Err(Fail::Reason(format!("no FunToken mapping found for bank denom \"{denom}\""))),
            _ => Err(Fail::Reason(format!(
                "multiple FunToken mappings found for bank denom \"{denom}\": {}",
                found.len()
            ))),
        }
    }
}

/// `tokenfactory.DenomStr.Validate`.
fn check_factory_denom(denom: &str) -> std::result::Result<(), String> {
    let parts: Vec<&str> = denom.split('/').collect();
    let problem = match parts[..] {
        ["tf", "", _] => "empty creator address",
        ["tf", _, ""] => "empty subdenom",
        ["tf", _, _] => return Ok(()),
        [_, _, _] => "missing denom prefix \"tf\"",
        _ => {
            return Err(format_error(
                "denom has invalid number of sections separated by '/'",
                &[],
            ))
        }
    };
    Err(format_error(denom, &[problem]))
}

fn format_error(denom: &str, reasons: &[&str]) -> String {
    let mut text =
        format!("denom format error: expected \"tf/{{creator-bech32}}/{{subdenom}}\", got {denom}");
    if !reasons.is_empty() {
        text.push_str(&format!(": [{}]", reasons.join(" ")));
    }
    text
}
