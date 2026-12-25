use nibiru_std::cw_schema::{cw_serde, QueryResponses};

#[cw_serde]
pub struct RoleMembers {
    pub role: String,
    #[serde(default)]
    pub members: Vec<String>,
}

#[cw_serde]
pub struct Sudoers {
    pub root: String,
    #[serde(default)]
    pub roles: Vec<RoleMembers>,
}

#[cw_serde]
#[derive(Default)]
pub struct ZeroGasActors {
    #[serde(default)]
    pub senders: Vec<String>,
    #[serde(default)]
    pub contracts: Vec<String>,
    #[serde(default)]
    pub always_zero_gas_contracts: Vec<String>,
}

#[cw_serde]
pub struct InstantiateMsg {
    pub adapter: String,
    pub sudoers: Sudoers,
    pub zero_gas_actors: Option<ZeroGasActors>,
    #[serde(default)]
    pub wasm_block_hooks_contract: String,
}

#[cw_serde]
pub struct ExecuteMsg {
    /// The original signer string from a validated protobuf message.
    /// Only the native adapter may submit this envelope.
    pub sender: String,
    pub action: Action,
}

#[cw_serde]
pub enum Action {
    ChangeRoot {
        new_root: String,
    },
    UpdateRoleMembers {
        role: String,
        #[serde(default)]
        add: Vec<String>,
        #[serde(default)]
        remove: Vec<String>,
    },
    EditZeroGasActors {
        actors: ZeroGasActors,
    },
    EditWasmBlockHooksContract {
        contract: String,
    },
}

#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(SudoersResponse)]
    Sudoers {},
    #[returns(ZeroGasActorsResponse)]
    ZeroGasActors {},
    #[returns(String)]
    WasmBlockHooksContract {},
    #[returns(bool)]
    HasPermission { actor: String, role: String },
}

#[cw_serde]
pub struct SudoersResponse {
    pub sudoers: Sudoers,
}

#[cw_serde]
pub struct ZeroGasActorsResponse {
    pub actors: ZeroGasActors,
}
