use super::*;
use crate::syntax::parse;

fn tx(query: &str) -> Result<Plan> {
    plan_tx(parse(query)?)
}

#[test]
fn height_conditions_become_bounds() {
    let heights = |query: &str| {
        let plan = tx(query).unwrap();
        assert!(plan.predicates.is_empty());
        (plan.heights.lower, plan.heights.upper, plan.empty)
    };
    assert_eq!(
        heights("tx.height>5 AND tx.height<9 AND tx.height>=2"),
        (6, Some(8), false)
    );
    assert_eq!(heights("tx.height=007"), (7, Some(7), false));
    assert!(heights("tx.height<0").2);
    assert!(heights("tx.height=1 AND tx.height=2").2);
    let huge = "99999999999999999999999999";
    assert_eq!(
        heights(&format!("tx.height<={huge}")),
        (0, Some(u64::MAX), false)
    );
    // Only the height of its own index is special.
    assert_eq!(tx("block.height>5").unwrap().predicates.len(), 1);
}

#[test]
fn ranges_on_one_attribute_join() {
    let plan = tx("a.b>1 AND a.b='x' AND a.b<=2.5 AND a.c>1").unwrap();
    assert_eq!(plan.predicates.len(), 3);
    let bounds = vec![(Op::Gt, "1".into()), (Op::Le, "2.5".into())];
    let joined = Test::Range(Bounds::Number {
        fractions: true,
        bounds,
    });
    assert_eq!(plan.predicates[0].test, joined);
}

#[test]
fn reports_the_messages_of_the_node() {
    let hash = "error during searching for a hash in the query: ";
    let cases = [
        (
            "tx.height='5'",
            "tx.height requires an integer operand".into(),
        ),
        (
            "tx.height>5.0",
            "tx.height requires an integer operand".into(),
        ),
        (
            "tx.hash EXISTS",
            format!(
                "{hash}tx.hash requires equality with a quoted hexadecimal hash"
            ),
        ),
        (
            "tx.hash='abc'",
            format!("{hash}encoding/hex: odd length hex string"),
        ),
        (
            "tx.hash='a\t'",
            format!("{hash}encoding/hex: invalid byte: U+0009"),
        ),
        (
            "tx.hash='zz'",
            format!("{hash}encoding/hex: invalid byte: U+007A 'z'"),
        ),
        (
            "a.b>1 AND a.b<DATE 2024-01-01",
            "a.b cannot combine numeric and temporal comparisons".into(),
        ),
    ];
    for (query, message) in cases {
        assert_eq!(
            tx(query).unwrap_err().to_string(),
            format!("invalid query: {message}")
        );
    }
    let block = plan_block(parse("block.height EXISTS").unwrap())
        .unwrap_err()
        .to_string();
    assert_eq!(
        block,
        "invalid query: block.height requires an integer comparison"
    );
}
