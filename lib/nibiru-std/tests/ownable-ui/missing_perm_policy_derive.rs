use nibiru_std::cw_schema::cw_serde;
use nibiru_std::ownable::ownable_execute;

#[ownable_execute(perms)]
#[cw_serde]
enum ExecuteMsg {
    Public {},
}

fn main() {}
