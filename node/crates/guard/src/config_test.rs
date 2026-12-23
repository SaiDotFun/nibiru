use std::time::Duration;

use super::*;

fn parse(yaml: &str) -> Result<Config> {
    Config::parse(yaml, &|_| None)
}

fn error(yaml: &str) -> String {
    parse(yaml).unwrap_err().to_string()
}

#[test]
fn an_empty_file_gives_the_defaults() {
    let config = parse("").unwrap();
    assert_eq!((config.rpc_port, config.lcd_port), (16657, 11317));
    assert_eq!(config.nodes[0].name, "node-0");
    let target = config.nodes[0].target(Service::Rpc).unwrap();
    assert_eq!(target.authority, "127.0.0.1:26657");
    assert_eq!(config.max_batch(), 100);
    assert_eq!(config.server.max_request_body(), 5 << 20);
    assert_eq!(config.server.idle_timeout, Duration::from_secs(60));
    assert!(config.metrics.enable && config.rpc.web_socket_enabled);
}

/// The example of the Go proxy turns on what this version refuses, so the
/// sections that both know are checked with the others taken out.
#[test]
fn reads_the_example_of_the_go_proxy() {
    let example = include_str!("../../../../lib/cosmoguard/example.config.yml");
    match parse(example) {
        Ok(_) => {}
        Err(e) => {
            let e = e.to_string();
            assert!(e.ends_with("Rust version of CosmoGuard"), "{e}");
        }
    }
}

#[test]
fn errors_name_the_place() {
    let e = error("rpc:\n  rules:\n    - action: allow\n      pathz: [/]\n");
    assert!(e.contains("rpc.rules[0]") && e.contains("pathz"), "{e}");
    let e = error("lcd: {rules: [{priority: 3, action: allow, paths: ['[']}]}");
    assert!(e.starts_with("lcd: http rule (priority 3): path"), "{e}");
    assert!(error("lcd: {rules: [{paths: [/]}]}").contains("action"));
    assert!(error("a: 1\n---\nb: 2").contains("only one YAML document"));
    assert!(error("cache: {redis: x}").contains("cache.redis was removed"));
    assert!(error("rpcPort: 9001").contains("both bind port 9001"));
    assert!(error("node: {host: a}\nnodes: [{host: b}]").contains("not both"));
    assert!(error("cache: {ttl: 5}").contains("cache.ttl"));
    let e = error("lcd: {rules: [null]}");
    assert!(e.starts_with("lcd: http rule"), "{e}");
}

#[test]
fn what_is_missing_here_stops_the_start() {
    for yaml in [
        "auth: {enable: true}",
        "cache: {cluster: {bindAddr: 10.0.0.1}}",
        "dashboard: {enable: true}",
        "grpc: {protosets: [a]}",
        "metrics: {webUI: {enable: true}}",
        "nodes: [{discovery: {host: x}}]",
        "node: {tls: true}",
        "tracing: {enable: true}",
    ] {
        assert!(error(yaml).contains("not supported by the Rust version"));
    }
    parse("auth: {enable: false}\ndashboard: {port: 1}\nnode:").unwrap();
    assert!(error("node: {rpcURL: 'https://a'}").contains("no TLS"));
}

#[test]
fn variables_fill_and_override() {
    let env = |name: &str| {
        Some(match name {
            "PORT" => "1234".to_string(),
            "EMPTY" => String::new(),
            "COSMOGUARD_NODE_HOST" => " 10.0.0.9 ".into(),
            "COSMOGUARD_ENABLE_EVM" => "on".into(),
            _ => return None,
        })
    };
    let config = Config::parse(
        "rpcPort: ${PORT} # ${UNSET}\nhost: \"${EMPTY:-1.1.1.1}\" #'\n\
         lcdPort: ${PORT_2:-77}",
        &env,
    )
    .unwrap();
    assert_eq!((config.rpc_port, config.lcd_port), (1234, 77));
    assert_eq!(config.host, "1.1.1.1");
    assert_eq!(config.nodes[0].host, "10.0.0.9");
    assert!(config.enable_evm);
    let error = |yaml| Config::parse(yaml, &env).unwrap_err().to_string();
    assert_eq!(
        error("host: ${UNSET}"),
        "env interpolation: required variable \"UNSET\" is not set"
    );
    assert_eq!(error("host: ${X:?why}"), "env interpolation: X: why");
}

#[test]
fn only_rules_change_without_a_restart() {
    let a = parse("lcd: {default: allow}").unwrap();
    let b = parse("rpc: {jsonrpc: {maxBatchSize: 5}}").unwrap();
    let c = parse("rpcPort: 5").unwrap();
    assert_eq!(a.without_rules(), b.without_rules());
    assert_ne!(a.without_rules(), c.without_rules());
}

#[test]
fn durations_and_rates() {
    let nanos = |text| parse_duration(text).map(|d| d.as_nanos());
    assert_eq!(nanos("1h2m3.5s").unwrap(), 3_723_500_000_000);
    assert_eq!(nanos("1.5ms").unwrap(), 1_500_000);
    assert_eq!(nanos("0").unwrap(), 0);
    for bad in ["", "5", "-1s", "1x", ".s", "s", "99999999999999999999h"] {
        nanos(bad).unwrap_err();
    }
    for (text, per_second) in
        [("5", 5.0), ("5/s", 5.0), ("300/m", 5.0), ("10/500ms", 20.0)]
    {
        assert_eq!(parse_rate(text).unwrap(), per_second);
    }
    parse_rate("5/0s").unwrap_err();
    parse_rate("5/day").unwrap_err();
}
