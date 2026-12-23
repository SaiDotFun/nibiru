use super::*;

/// The table of `TestParseValid` in the Go parser.
#[test]
fn accepts_what_the_node_accepts() {
    let valid = [
        "tm.events.type='NewBlock'",
        "tm.events.type = 'NewBlock'",
        "tm.events.name = ''",
        "tm.events.type='TIME'",
        "tm.events.type='DATE'",
        "tm.events.type='='",
        "tm.events.type='NewBlock' AND abci.account.name='Igor'",
        "abci.account.name CONTAINS 'Igor'",
        "tx.date > DATE 2013-05-03",
        "tx.date < DATE 2013-05-03",
        "tx.date <= DATE 2013-05-03",
        "tx.date >= DATE 2013-05-03",
        "tx.date > TIME 2013-05-03T14:45:00+07:00",
        "tx.date < TIME 2013-05-03T14:45:00-02:00",
        "tx.date <= TIME 2013-05-03T14:45:00Z",
        "account.balance=100",
        "account.balance >= 200",
        "slashing.amount EXISTS",
        "slashing.amount EXISTS AND account.balance=100",
        "account.balance=100 AND slashing.amount EXISTS",
        "slashing EXISTS",
        "hash='136E18F7E4C348B780CF873A0BF43922E5BAFA63'",
        "cosm-wasm.transfer_amount=100",
        "9tokens.owner='alice' AND $custom.action CONTAINS 'send'",
        "1=2 AND AND EXISTS",
        "TIME = DATE 2025-01-02 AND DATE = TIME 2025-01-02T01:30:00Z",
        "(a.b=1 AND (c.d EXISTS))",
    ];
    for query in valid {
        assert!(parse(query).is_ok(), "{query}: {:?}", parse(query));
    }
    let invalid = [
        "tm.events.type='TIME",
        "tm.events.type=TIME'",
        "tm.events.type==",
        "tm.events.type=NewBlock",
        ">==",
        "tm.events.type 'NewBlock' =",
        "tm.events.type>'NewBlock'",
        "",
        "=",
        "='NewBlock'",
        "tm.events.type=",
        "tm.events.typeNewBlock",
        "tm.events.type'NewBlock'",
        "'NewBlock'",
        "NewBlock",
        "tm.events.type='NewBlock' AND",
        "tm.events.type='NewBlock' AN",
        "tm.events.type='NewBlock' AN tm.events.type='NewBlockHeader'",
        "AND tm.events.type='NewBlock' ",
        "tx.date >= DAT 2013-05-03",
        "tx.date <= DATE2013-05-03",
        "tx.date <= DATE -05-03",
        "tx.date >= DATE 20130503",
        "tx.date >= DATE 2013+01-03",
        "tx.date >= DATE 0013-01-03",
        "tx.date >= DATE 2013-31-03",
        "tx.date >= DATE 2013-01-83",
        "tx.date >= TIME2013-05-03T14:45:00Z",
        "tx.date = IME 2013-05-03T14:45:00Z",
        "tx.date = TIME 2013-05-:45:00Z",
        "tx.date >= TIME 2013-05-03T14:45:00",
        "tx.date >= TIME 0013-00-00T14:45:00Z",
        "tx.date >= TIME 2013+05=03T14:45:00Z",
        "account.balance >= -300",
        "account.balance >>= 400",
        "account.balance=33.22.1",
        "hash=136E18F7E4C348B780CF873A0BF43922E5BAFA63",
    ];
    for query in invalid {
        assert!(parse(query).is_err(), "{query}: {:?}", parse(query));
    }
}

#[test]
fn reads_tags_operators_and_arguments() {
    let got =
        parse("AND<=1.50 AND é/x CONTAINS 'it''s' ").map_err(|e| e.to_string());
    // The second quoted string starts where a boolean operator has to be.
    assert_eq!(
        got.unwrap_err(),
        "invalid query: offset 32: unexpected string"
    );
    let got = parse("(AND<=1.50) AND é/x CONTAINS 'a = b'").unwrap();
    let tag = |s: &str| s.to_string();
    let expected = [
        Condition {
            tag: tag("AND"),
            op: Op::Le,
            arg: Arg::Number("1.50".into()),
        },
        Condition {
            tag: tag("é/x"),
            op: Op::Contains,
            arg: Arg::String("a = b".into()),
        },
    ];
    assert_eq!(got, expected);
}

#[test]
fn enforces_the_limits() {
    let message = |query: &str| parse(query).unwrap_err().to_string();
    let repeat = |n: usize| vec!["a.b=1"; n].join(" AND ");
    assert_eq!(parse(&repeat(32)).unwrap().len(), 32);
    assert!(
        message(&repeat(33)).ends_with("maximum query condition count exceeded")
    );
    let nested = |n: usize| format!("{}a.b=1{}", "(".repeat(n), ")".repeat(n));
    assert!(parse(&nested(8)).is_ok());
    assert!(
        message(&nested(9)).ends_with("maximum query nesting depth exceeded")
    );
    assert!(message(&" ".repeat(513)).ends_with("maximum query length exceeded"));
    assert!(message("a.b=1 OR c.d=2")
        .ends_with("OR is not supported in indexed queries"));
}
