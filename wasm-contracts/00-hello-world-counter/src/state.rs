use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw::Addr;
use nibiru_std::cw_state::Item;

pub const STATE: Item<State> = Item::new("state");

#[cw_serde]
pub struct State {
    pub count: i64,
    pub owner: Addr,
}
