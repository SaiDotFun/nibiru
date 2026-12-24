use serde_json::Value;

use super::*;

fn pool(upstream: &str, nodes: &[&str]) -> Upstreams {
    let nodes: String = nodes
        .iter()
        .enumerate()
        .map(|(i, n)| format!("- {{name: n{i}, host: 127.0.0.1{n}}}\n"))
        .collect();
    let text = format!("upstream: {{{upstream}}}\nnodes:\n{nodes}");
    let config = Config::parse(&text, &|_| None).unwrap();
    Upstreams::new(&config, Service::Lcd, &Metrics::new()).unwrap()
}

fn picks(pool: &Upstreams, count: usize) -> String {
    let name = |_| pool.pick(&[]).unwrap().name[1..].to_string();
    (0..count).map(name).collect()
}

#[test]
fn strategies() {
    let two = ["", ""];
    assert_eq!(picks(&pool("strategy: round-robin", &two), 5), "01010");
    let weighted = [", weight: 3", ", weight: 1"];
    let weighted = pool("strategy: weighted-round-robin", &weighted);
    assert_eq!(picks(&weighted, 8), "00010001");
    assert_eq!(picks(&pool("strategy: primary-failover", &two), 3), "000");
    let least = pool("strategy: least-conn", &two);
    let busy = least.all[0].begin();
    assert_eq!(picks(&least, 3), "111");
    drop(busy);
    assert!(picks(&least, 2).contains('0'));
}

#[test]
fn other_upstreams_come_next() {
    let pool = pool("strategy: primary-failover", &["", "", ""]);
    let first = pool.pick(&[]).unwrap();
    let second = pool.pick(&[first.clone()]).unwrap();
    assert_eq!((&*first.name, &*second.name), ("n0", "n1"));
    pool.all[0].set_healthy(false);
    assert_eq!(picks(&pool, 2), "11");
    // All of them are ill, so any may try.
    pool.all.iter().for_each(|u| u.set_healthy(false));
    assert!(pool.pick(&[]).is_some());
}

#[test]
fn breaker_lets_one_request_probe() {
    let breaker = ", circuitBreaker: {enable: true, consecutiveFailures: 2, \
                   cooldownPeriod: 50ms}";
    let pool = pool("strategy: primary-failover", &[breaker, ""]);
    let first = &pool.all[0];
    first.record(false);
    first.record(true);
    first.record(false);
    assert_eq!(picks(&pool, 1), "0");
    first.record(false);
    assert_eq!(picks(&pool, 2), "11");
    std::thread::sleep(Duration::from_millis(60));
    assert_eq!(picks(&pool, 3), "011");
    // The probe ended without an answer, so the next one probes.
    first.record_neutral();
    assert_eq!(picks(&pool, 2), "01");
    first.record(false);
    assert_eq!(picks(&pool, 2), "11");
    std::thread::sleep(Duration::from_millis(60));
    assert_eq!(picks(&pool, 1), "0");
    first.record(true);
    assert_eq!(picks(&pool, 2), "00");
}

/// The headers that the Go proxy sends to a node, as its test recorded them.
#[test]
fn sends_the_headers_of_the_go_proxy() {
    let text = include_str!(
        "../../../../lib/cosmoguard/pkg/cosmoguard/testdata/\
         upstream_request_wire.json"
    );
    let expected: Value = serde_json::from_str(text).unwrap();
    let hop = "Connection: keep-alive, X-Remove|X-Remove: private|\
        Keep-Alive: timeout=5|Proxy-Connection: keep-alive|\
        Proxy-Authenticate: Basic|Proxy-Authorization: Basic Zm9vOmJhcg==|\
        Te: gzip, trailers|Trailer: X-Foo|Upgrade: unused";
    let untrusted = "X-Forwarded-For: 203.0.113.7, 198.51.100.3|\
        X-Forwarded-For: 10.0.0.1|X-Forwarded-Host: spoofed.example|\
        X-Forwarded-Proto: https|Forwarded: for=203.0.113.7;proto=https|\
        Via: 1.1 edge|X-Real-Ip: 203.0.113.8";
    let trusted = "X-Forwarded-For: 203.0.113.7, 198.51.100.3|\
        X-Forwarded-For: 10.0.0.1|Forwarded: for=203.0.113.7;proto=https|\
        Via: 1.1 edge";
    let post = "Content-Type: text/plain|X-Multi: one|X-Multi: two|\
        Content-Length: 5";
    for (name, client, headers) in [
        ("get", "192.0.2.1", ""),
        ("post", "192.0.2.1", post),
        ("untrusted forwarding", "192.0.2.9", untrusted),
        ("trusted forwarding", "10.0.0.2", trusted),
        ("hop headers", "192.0.2.1", hop),
        ("http 1.0", "192.0.2.1", "Connection: close"),
    ] {
        let headers = headers.split('|').filter_map(|l| l.split_once(": "));
        let headers = headers
            .map(|(n, v)| (n.parse::<HeaderName>().unwrap(), v.parse().unwrap()))
            .collect();
        let host = HeaderValue::from_static("rpc.public.example:8080");
        let client = client.parse().unwrap();
        let sent = Forward::new(
            Method::GET,
            "/status".into(),
            host.clone(),
            headers,
            client,
        );
        let mut want = HeaderMap::new();
        for (name, values) in expected[name]["Header"].as_object().unwrap() {
            for value in values.as_array().unwrap() {
                let name: HeaderName = name.parse().unwrap();
                want.append(name, value.as_str().unwrap().parse().unwrap());
            }
        }
        // Go adds the first one for itself, and hyper the length.
        want.remove(header::ACCEPT_ENCODING);
        want.remove(header::CONTENT_LENGTH);
        assert_eq!(sent.headers, want, "{name}");
        let target = |own_host| Target {
            authority: "node:80".into(),
            own_host,
        };
        let host_of = |own| sent.to(&target(own)).headers()["host"].clone();
        assert_eq!(host_of(false), host);
        assert_eq!(host_of(true), "node");
    }
}
