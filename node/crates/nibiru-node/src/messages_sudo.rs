//! The messages of x/sudo and x/mint, which the contracts registered for these
//! roles execute. The contracts' own events are dropped, as in Go.

use nibiru_node_fees::{self as fees, bech32_address, module_address, GasKv};
use nibiru_node_store::{apply, Overlay};
use nibiru_node_tx::Int;
use nibiru_node_types::{AnyMsg, Event, ExecResult, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{self as wasm, keys, Code, Ctx, State, WasmHost};
use nibiru_std::proto::nibiru::sudo as proto;
use nibiru_std::proto::nibiru::sudo::Sudoers;
use prost::Message;
use revm::primitives::ruint::aliases::U512;

use crate::messages::{action, decode, object, parse_address, proto_int};
use crate::mint::{event, MINT};
use crate::modules::sudo_key;
use crate::tx::go_json;

pub(crate) const SUDO: &str = "x/sudo";

const UNAUTHORIZED: Code = Code {
    codespace: "sudo",
    code: 2,
    text: "unauthorized: missing sudo permissions",
};

const UNKNOWN_ADDRESS: Code = Code {
    codespace: "sdk",
    code: 9,
    text: "unknown address",
};

const EDIT_HOOKS: &str = "edit_wasm_block_hooks_contract";

/// Messages of `nibiru.inflation.v1`. nibiru-std's do not tell an empty number
/// from an absent one, and Go does.
mod inflation {
    pub use nibiru_std::proto::nibiru::inflation::{
        InflationDistribution, MsgToggleInflation,
    };

    #[derive(Clone, PartialEq, prost::Message)]
    pub struct MsgEditInflationParams {
        #[prost(string, tag = "1")]
        pub sender: String,
        #[prost(string, repeated, tag = "3")]
        pub polynomial_factors: Vec<String>,
        #[prost(message, optional, tag = "4")]
        pub inflation_distribution: Option<InflationDistribution>,
        #[prost(string, optional, tag = "5")]
        pub epochs_per_period: Option<String>,
        #[prost(string, optional, tag = "6")]
        pub periods_per_year: Option<String>,
        #[prost(string, optional, tag = "7")]
        pub max_period: Option<String>,
    }
}

/// Events that Go adds after the call.
#[derive(Clone, Debug, PartialEq)]
enum Report {
    Nothing,
    /// The role members after the change.
    Members,
    /// The new hooks contract, and the role members.
    Hooks(String),
}

/// A checked message as the call that the Go node's adapter makes.
#[derive(Debug)]
struct Call {
    role: &'static str,
    signer: Vec<u8>,
    json: String,
    report: Report,
}

fn invalid(text: impl Into<String>) -> wasm::Error {
    wasm::Error::undefined(text)
}

/// An account, as Go's `AccAddressFromBech32` reads it.
fn account(text: &str) -> wasm::Result<Vec<u8>> {
    parse_address(text, "nibi").map_err(|error| {
        // Only the check of the length has a registered error.
        if error.starts_with("address length") {
            UNKNOWN_ADDRESS.wrap(error)
        } else {
            invalid(error)
        }
    })
}

/// Go's `fmt.Errorf("prefix: %w", err)`, which loses the registered code.
fn plain(prefix: &str, error: wasm::Error) -> wasm::Error {
    match error {
        wasm::Error::Abci { message, .. } => {
            invalid(format!("{prefix}: {message}"))
        }
        other => other,
    }
}

/// Go's `IsHexAddress`.
fn hex_address(text: &str) -> Option<Vec<u8>> {
    let digits = text
        .strip_prefix("0x")
        .or_else(|| text.strip_prefix("0X"))
        .unwrap_or(text);
    hex::decode(digits).ok().filter(|bytes| bytes.len() == 20)
}

/// An account in bech32 or in Ethereum's form.
fn any_address(text: &str) -> wasm::Result<Vec<u8>> {
    match hex_address(text) {
        Some(address) => Ok(address),
        None => parse_address(text, "nibi").map_err(invalid),
    }
}

/// The call that x-sudo takes from the adapter, for the signer it names.
fn sudo_call(sender: &str, name: &str, fields: &[(&str, String)]) -> Call {
    let json = object(&[
        ("action", action(name, fields)),
        ("sender", go_json(&sender)),
    ]);
    Call {
        role: SUDO,
        signer: module_address("x-sudo-adapter").to_vec(),
        json,
        report: Report::Nothing,
    }
}

/// Refuses what Go's `ValidateBasic` refuses, and returns whether these modules
/// have the message.
pub(crate) fn validate(msg: &AnyMsg) -> wasm::Result<bool> {
    Ok(parse(msg)?.is_some())
}

fn parse(msg: &AnyMsg) -> wasm::Result<Option<Call>> {
    Ok(Some(match msg.type_url.as_str() {
        "/nibiru.sudo.v1.MsgEditSudoers" => {
            let m: proto::MsgEditSudoers = decode(msg)?;
            account(&m.sender)?;
            if m.action != EDIT_HOOKS {
                let text = format!(
                    "invalid action type {}, expected one of [{EDIT_HOOKS}]",
                    m.action
                );
                return Err(invalid(text));
            }
            let [contract] = &m.contracts[..] else {
                return Err(invalid(format!(
                    "{EDIT_HOOKS} action expects exactly one contract argument, got {}",
                    m.contracts.len()
                )));
            };
            // An empty text removes the contract.
            if !contract.is_empty() {
                let length = account(contract)?.len();
                if length != 32 {
                    return Err(invalid(format!(
                        "wasm block hooks contract address must be 32 bytes, got {length}"
                    )));
                }
            }
            let fields = [("contract", go_json(contract))];
            Call {
                report: Report::Hooks(contract.clone()),
                ..sudo_call(&m.sender, EDIT_HOOKS, &fields)
            }
        }
        "/nibiru.sudo.v1.MsgChangeRoot" => {
            let m: proto::MsgChangeRoot = decode(msg)?;
            account(&m.sender)?;
            account(&m.new_root)?;
            let fields = [("new_root", go_json(&m.new_root))];
            sudo_call(&m.sender, "change_root", &fields)
        }
        "/nibiru.sudo.v1.MsgUpdateRoleMembers" => {
            let m: proto::MsgUpdateRoleMembers = decode(msg)?;
            account(&m.sender)?;
            if m.role.is_empty() || m.role.trim() != m.role {
                return Err(invalid(
                    "role must be nonempty without surrounding whitespace",
                ));
            }
            let addresses = |members: &[String]| {
                let members = members.iter().map(|text| any_address(text));
                members.collect::<wasm::Result<Vec<_>>>()
            };
            let added = addresses(&m.add)?;
            for member in addresses(&m.remove)? {
                if added.contains(&member) {
                    return Err(invalid(format!(
                        "member {} cannot be added and removed together",
                        bech32_address(&member)
                    )));
                }
            }
            let fields = [
                ("add", go_json(&m.add)),
                ("remove", go_json(&m.remove)),
                ("role", go_json(&m.role)),
            ];
            Call {
                report: Report::Members,
                ..sudo_call(&m.sender, "update_role_members", &fields)
            }
        }
        "/nibiru.sudo.v1.MsgEditZeroGasActors" => {
            let m: proto::MsgEditZeroGasActors = decode(msg)?;
            let actors = m.actors.unwrap_or_default();
            let prefix = "ZeroGasActors stateless validation error";
            for contract in &actors.contracts {
                any_address(contract).map_err(|e| plain(prefix, e))?;
            }
            for contract in &actors.always_zero_gas_contracts {
                hex_address(contract).ok_or_else(|| {
                    invalid(format!(
                        "{prefix}: EIP55AddrError: input \"{contract}\" is not an ERC55-compliant, 20 byte hex address"
                    ))
                })?;
            }
            for sender in actors.senders.iter().chain([&m.sender]) {
                account(sender).map_err(|e| plain(prefix, e))?;
            }
            let lists = [
                ("senders", &actors.senders),
                ("contracts", &actors.contracts),
                (
                    "always_zero_gas_contracts",
                    &actors.always_zero_gas_contracts,
                ),
            ];
            let lists: Vec<_> = lists
                .into_iter()
                .filter(|(_, list)| !list.is_empty())
                .map(|(name, list)| (name, go_json(list)))
                .collect();
            let fields = [("actors", object(&lists))];
            sudo_call(&m.sender, "edit_zero_gas_actors", &fields)
        }
        "/nibiru.inflation.v1.MsgToggleInflation" => {
            let m: inflation::MsgToggleInflation = decode(msg)?;
            let fields = [("enabled", m.enable.to_string())];
            Call {
                role: MINT,
                signer: account(&m.sender)?,
                json: action("toggle_inflation", &fields),
                report: Report::Nothing,
            }
        }
        "/nibiru.inflation.v1.MsgEditInflationParams" => {
            let m: inflation::MsgEditInflationParams = decode(msg)?;
            Call {
                role: MINT,
                signer: account(&m.sender)?,
                json: inflation_params(&m)?,
                report: Report::Nothing,
            }
        }
        _ => return Ok(None),
    }))
}

/// A decimal in units of 10^-18. These have up to 315 bits in Go.
#[derive(Clone, Copy, Debug, PartialEq)]
struct Decimal {
    negative: bool,
    units: U512,
}

const ONE: u64 = 1_000_000_000_000_000_000;
const DECIMAL_BITS: usize = 315;

impl Decimal {
    const ONE: Self = Self {
        negative: false,
        units: U512::from_limbs([ONE, 0, 0, 0, 0, 0, 0, 0]),
    };

    fn add(self, other: Self) -> wasm::Result<Self> {
        let (large, small) = if self.units >= other.units {
            (self, other)
        } else {
            (other, self)
        };
        let units = if self.negative == other.negative {
            large.units + small.units
        } else {
            large.units - small.units
        };
        if units.bit_len() > DECIMAL_BITS {
            return Err(fees::sdk::panicked("Int overflow").into());
        }
        let negative = large.negative && !units.is_zero();
        Ok(Self { negative, units })
    }

    /// The protobuf form, an integer. `None` is Go's nil: the text is empty.
    fn parse(text: &str) -> wasm::Result<Option<Self>> {
        let digits = text.strip_prefix(['-', '+']).unwrap_or(text);
        // `proto_int` knows all of Go's syntax, but only 256 bits.
        let plain = digits.bytes().all(|c| c.is_ascii_digit());
        if plain && !digits.is_empty() && !digits.starts_with('0') {
            let units = U512::from_str_radix(digits, 10).ok();
            let units = units.filter(|units| units.bit_len() <= DECIMAL_BITS);
            let units = units
                .ok_or_else(|| fees::sdk::tx_decode("decimal out of range"))?;
            return Ok(Some(Self {
                negative: text.starts_with('-'),
                units,
            }));
        }
        let number = proto_int(text)?;
        Ok(number.map(|Int { negative, abs }| Self {
            negative,
            units: U512::from(abs),
        }))
    }

    fn json(&self) -> String {
        go_json(&self.to_string())
    }
}

impl std::fmt::Display for Decimal {
    fn fmt(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
        let sign = if self.negative { "-" } else { "" };
        let (whole, rest) = self.units.div_rem(Self::ONE.units);
        write!(f, "{sign}{whole}.{:0>18}", rest.to_string())
    }
}

/// The JSON of the parameters to change. Go writes `null` for the others.
fn inflation_params(
    m: &inflation::MsgEditInflationParams,
) -> wasm::Result<String> {
    let null = || "null".to_string();
    let mut distribution = null();
    if let Some(d) = &m.inflation_distribution {
        // The checks go in this order, and the JSON in the other.
        let part = |text: &str, name: &str| {
            Decimal::parse(text)?.ok_or_else(|| {
                invalid(format!(
                    "inflation distribution {name} should not be nil"
                ))
            })
        };
        let community = part(&d.community_pool, "community pool")?;
        let staking = part(&d.staking_rewards, "staking rewards")?;
        let reserves = part(&d.strategic_reserves, "strategic reserves")?;
        let sum = staking.add(community)?.add(reserves)?;
        if sum != Decimal::ONE {
            let text = "inflation distribution sum should be 1, got";
            return Err(invalid(format!("{text} {sum}")));
        }
        distribution = object(&[
            ("staking_rewards", staking.json()),
            ("community_pool", community.json()),
            ("strategic_reserves", reserves.json()),
        ]);
    }
    let factors = &m.polynomial_factors;
    if !factors.is_empty() && factors.len() != 6 {
        return Err(invalid(format!(
            "polynomial factors should have 6 elements, got {}",
            factors.len()
        )));
    }
    // Go writes its nil decimal as a bare zero.
    let factor = |text: &String| {
        let factor = Decimal::parse(text)?;
        Ok(factor.map_or_else(|| go_json(&"0"), |d| d.json()))
    };
    let factors: Vec<_> =
        factors.iter().map(factor).collect::<wasm::Result<_>>()?;
    let number = |text: &Option<String>| {
        let Some(text) = text else {
            return Ok(null());
        };
        // Go prints its nil number as zero.
        let zero = Int {
            negative: false,
            abs: Default::default(),
        };
        let Int { negative, abs } = proto_int(text)?.unwrap_or(zero);
        let sign = if negative { "-" } else { "" };
        Ok::<_, wasm::Error>(go_json(&format!("{sign}{abs}")))
    };
    let fields = [
        ("epochs_per_period", number(&m.epochs_per_period)?),
        ("inflation_distribution", distribution),
        ("max_period", number(&m.max_period)?),
        ("periods_per_year", number(&m.periods_per_year)?),
        (
            "polynomial_factors",
            if factors.is_empty() {
                null()
            } else {
                format!("[{}]", factors.join(","))
            },
        ),
    ];
    Ok(action("edit_params", &fields))
}

/// Runs a message whose signer was checked. `None` is a message of another
/// module. After an error nothing is written, and the gas is used.
pub(crate) fn run(
    host: &WasmHost,
    ctx: &Ctx,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    msg: &AnyMsg,
) -> wasm::Result<Option<ExecResult>> {
    let Some(call) = parse(msg)? else {
        return Ok(None);
    };
    let Some(contract) = store.get(&keys::x_contract(call.role))? else {
        return Ok(None);
    };
    let before = gas.used();
    if call.role == MINT {
        check_chain_params(store, gas, &call.signer)?;
        // Go's Wasm keeper looks the contract up for gas here.
        GasKv::new(store, gas).get(&keys::x_contract(MINT))?;
    }
    let mut branch = Overlay::new(&*store as &dyn KvRead);
    let state = &mut State {
        store: &mut branch,
        gas,
        events: &mut vec![],
    };
    let json = call.json.as_bytes();
    host.execute(ctx, state, &contract, &call.signer, json, &[])
        .map_err(|e| match call.role {
            SUDO => plain("x-sudo", e),
            _ => e,
        })?;
    let events = report(&mut branch, gas, call.report)?;
    apply(branch.into_batch(), store)?;
    Ok(Some(ExecResult {
        data: vec![],
        events,
        gas_used: gas.used() - before,
    }))
}

/// The root and role members, for the gas of one read. Go looks for the
/// contract without gas.
fn sudoers(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
) -> wasm::Result<Sudoers> {
    let corrupt =
        |e: String| wasm::Error::Store(format!("corrupt sudoers: {e}"));
    let contract = store.get(&keys::x_contract(SUDO))?;
    let key = match &contract {
        Some(contract) => {
            [&keys::contract_store(contract)[..], b"sudoers"].concat()
        }
        None => sudo_key(1),
    };
    let record = GasKv::new(store, gas).get(&key)?;
    let record = record.ok_or_else(|| corrupt("no record".into()))?;
    match contract {
        Some(_) => {
            serde_json::from_slice(&record).map_err(|e| corrupt(e.to_string()))
        }
        None => Sudoers::decode(&record[..]).map_err(|e| corrupt(e.to_string())),
    }
}

/// Go's `CheckPermissions` for the root and for the members of chain_params.
fn check_chain_params(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    signer: &[u8],
) -> wasm::Result<()> {
    let sudoers = sudoers(store, gas)?;
    let actor = bech32_address(signer);
    let member = sudoers
        .roles
        .iter()
        .any(|r| r.role == "chain_params" && r.members.contains(&actor));
    if member || sudoers.root == actor {
        return Ok(());
    }
    Err(UNAUTHORIZED.wrap(format!(
        "address {actor} requires root or role \"chain_params\""
    )))
}

fn report(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    report: Report,
) -> wasm::Result<Vec<Event>> {
    let (mut events, name) = match report {
        Report::Nothing => return Ok(vec![]),
        Report::Members => (vec![], "update_role_members"),
        Report::Hooks(contract) => {
            let update = event(
                "wasm_block_hooks_contract_update",
                &[("wasm_block_hooks_contract", contract)],
            );
            (vec![update], EDIT_HOOKS)
        }
    };
    let sudoers = go_json(&sudoers(store, gas)?);
    events.push(event(
        "nibiru.sudo.v1.EventUpdateSudoers",
        &[("action", go_json(&name)), ("sudoers", sudoers)],
    ));
    Ok(events)
}
