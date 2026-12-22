#![cfg(feature = "contract")]

use nibiru_std::{addr, cw::testing::MockApi};

#[test]
fn generated_addr_matches_mock_api() {
    assert_eq!(
        addr!("creator"),
        MockApi::default().addr_make("creator").as_str()
    );
    assert_eq!(addr!(""), MockApi::default().addr_make("").as_str());
}
