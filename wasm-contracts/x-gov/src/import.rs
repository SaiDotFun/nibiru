use nibiru_std::cw::{DepsMut, Response, StdError};
use nibiru_std::cw_schema::cw_serde;

use crate::{error::ContractError, msg::HostMsg};

#[cw_serde]
pub struct ImportMsg {}

pub fn import(
    _deps: DepsMut,
    _msg: ImportMsg,
) -> Result<Response<HostMsg>, ContractError> {
    Err(StdError::generic_err("import is not implemented").into())
}
