#![cfg(feature = "contract")]

#[test]
fn invalid_perm_policies_fail_to_compile() {
    let tests = trybuild::TestCases::new();
    tests.compile_fail("tests/ownable-ui/*.rs");
}
