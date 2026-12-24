use hyper::header::HeaderMap;
use serde_json::json;

use super::*;

fn rules(yaml: &str) -> Rules {
    let config = Config::parse(yaml, &|_| None).unwrap();
    Rules::new(&config, None).unwrap()
}

fn matches(rule: &str, target: &str, headers: &[(&str, &str)]) -> bool {
    let yaml = format!("lcd: {{rules: [{{action: allow, {rule}}}]}}");
    let (path, query) = target.split_once('?').unwrap_or((target, ""));
    let headers: HeaderMap = headers
        .iter()
        .map(|(k, v)| (k.parse().unwrap(), v.parse().unwrap()))
        .collect::<Vec<(HeaderName, _)>>()
        .into_iter()
        .collect();
    rules(&yaml).lcd.rules[0].matches.matches(&HttpView {
        method: "GET",
        path,
        query: &Query::parse(query),
        headers: &headers,
        source: "10.1.2.3".parse().unwrap(),
    })
}

#[test]
fn http_rules_combine_their_conditions() {
    assert!(matches("paths: [/a/*], methods: [get]", "/a/b", &[]));
    assert!(!matches("paths: [/a/*], methods: [post]", "/a/b", &[]));
    assert!(matches("query: {page: 1}", "/?page=1&page=2", &[]));
    assert!(!matches("query: {page: 1}", "/?page=12", &[]));
    assert!(matches("match: {query: {q: absent}}", "/", &[]));
    // The older form has no keywords.
    assert!(!matches("query: {q: absent}", "/", &[]));
    assert!(matches("query: {q: present}", "/?q=present", &[]));
    let any = "match: {any: [{path: /x}, {sourceIP: 10.0.0.0/8}], \
               none: [{header: {x-a: 'b*'}}]}";
    assert!(matches(any, "/", &[("x-a", "c")]));
    assert!(!matches(any, "/", &[("x-a", "bc")]));
    assert!(!matches(
        "match: {header: {host: present}}",
        "/",
        &[("host", "a")]
    ));
}

#[test]
fn json_rpc_rules_look_at_params() {
    let matches = |rule: &str, method: &str, params: Value| {
        let yaml =
            format!("evm: {{rpc: {{rules: [{{action: allow, {rule}}}]}}}}");
        let rules = rules(&yaml);
        rules.evm_rpc.rules[0].matches.matches(method, || &params)
    };
    assert!(matches("methods: ['eth_*']", "eth_call", Value::Null));
    assert!(!matches("methods: ['eth_*']", "net_x", Value::Null));
    let named = "params: {height: 5, path: '/a/*', x: null}";
    assert!(matches(
        named,
        "m",
        json!({"height": 5.0, "path": "/a/b", "x": null, "more": 1})
    ));
    assert!(!matches(
        named,
        "m",
        json!({"height": "5", "path": "/a/b", "x": null})
    ));
    assert!(!matches(named, "m", json!({"height": 5, "path": "/a/b"})));
    let list = "params: [true, 'a*']";
    assert!(matches(list, "m", json!([true, "ab", 3])));
    assert!(!matches(list, "m", json!([true])));
    assert!(!matches(list, "m", json!({"0": true})));
}

#[test]
fn rules_run_by_priority_and_keep_their_limits() {
    let yaml = "lcd: {rules: [{action: deny, tag: last}, \
                {action: allow, priority: 5, rateLimit: {rate: 1/h}}]}";
    let first = rules(yaml);
    assert_eq!(&*first.lcd.rules[1].id, "last");
    let ip = "1.1.1.1".parse().unwrap();
    first.lcd.rules[0].take(ip).unwrap();
    let config = Config::parse(yaml, &|_| None).unwrap();
    let second = Rules::new(&config, Some(&first)).unwrap();
    second.lcd.rules[0].take(ip).unwrap_err();
    second.lcd.rules[0]
        .take("1.1.1.2".parse().unwrap())
        .unwrap();
}

#[test]
fn bad_cache_settings() {
    let error = |section: &str, cache: &str| {
        let yaml = format!(
            "{section}: {{rules: [{{action: allow, cache: {{{cache}}}}}]}}"
        );
        Config::parse(&yaml, &|_| None)
            .map(drop)
            .unwrap_err()
            .to_string()
    };
    assert!(error("lcd", "timeoutCooldown: 1s").contains("requires"));
    assert!(error("grpc", "enable: true, timeoutCooldown: 1s")
        .contains("requires HTTP"));
    assert!(error("lcd", "enable: true, cacheErrorClass: deterministic")
        .contains("JSON-RPC rule"));
    assert!(
        error("lcd", "enable: true, timeoutCooldown: 1s, coalesce: false")
            .contains("coalescing")
    );
    assert!(error("grpc", "keyMode: canonical").contains("not supported"));
    assert!(error("lcd", "keyMetadata: ['a b']").contains("header name"));
}

#[test]
fn the_client_is_the_last_untrusted_hop() {
    let trusted: Vec<Cidr> =
        vec!["10.0.0.0/8".parse().unwrap(), "::1".parse().unwrap()];
    let source = |peer: &str, headers: &[(&'static str, &str)]| {
        let mut map = HeaderMap::new();
        for (name, value) in headers {
            map.append(*name, value.parse().unwrap());
        }
        source_ip(peer.parse().unwrap(), &map, &trusted).to_string()
    };
    let xff = "x-forwarded-for";
    assert_eq!(source("9.9.9.9", &[(xff, "1.1.1.1")]), "9.9.9.9");
    assert_eq!(source("10.0.0.1", &[(xff, "6.6.6.6, 1.1.1.1")]), "1.1.1.1");
    assert_eq!(
        source("::ffff:10.0.0.1", &[(xff, "1.1.1.1:80"), (xff, "10.2.2.2")]),
        "1.1.1.1"
    );
    assert_eq!(source("::1", &[(xff, "[2001:db8::1]:80")]), "2001:db8::1");
    assert_eq!(source("::1", &[(xff, "junk")]), "::1");
    assert_eq!(source("::1", &[("x-real-ip", "2.2.2.2")]), "2.2.2.2");
}

#[test]
fn go_durations() {
    let text = |nanos| go_duration(Duration::from_nanos(nanos));
    assert_eq!(text(0), "0s");
    assert_eq!(text(1_500_000), "1.5ms");
    assert_eq!(text(30_000_000_000), "30s");
    assert_eq!(text(3_600_000_000_000), "1h0m0s");
    assert_eq!(text(90_500_000_000), "1m30.5s");
}
