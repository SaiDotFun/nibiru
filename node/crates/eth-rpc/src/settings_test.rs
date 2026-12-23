use super::*;

/// The file of a node, as far as this crate reads it.
#[derive(Deserialize)]
struct App {
    #[serde(rename = "json-rpc")]
    json_rpc: Settings,
}

fn read(section: &str) -> Result<Settings, String> {
    let app = toml::from_str::<App>(&format!("[json-rpc]\n{section}"));
    app.map(|app| app.json_rpc).map_err(|e| e.to_string())
}

#[test]
fn reads_the_default_file_of_go() {
    // Written by `testdata/app_toml.go`.
    let file = include_str!("../testdata/app.toml");
    let go = toml::from_str::<App>(file).unwrap().json_rpc;
    assert_eq!(go, Settings::default());
    // A key that is missing has the value that Go writes for it.
    assert_eq!(go, read("").unwrap());
    assert_eq!(go.limits, Limits::default());
    assert_eq!(go.server, ServerLimits::default());
    assert!(go.addresses.is_empty(), "off, as in Go");

    let on = file.replace(
        "[json-rpc]\n\n# Enable defines if the gRPC server should be enabled.\n\
         enable = false",
        "[json-rpc]\nenable = true",
    );
    let on = toml::from_str::<App>(&on).unwrap().json_rpc;
    assert_eq!(on.addresses, ["127.0.0.1:8545", "127.0.0.1:8546"]);
}

#[test]
fn each_setting_has_its_effect() {
    let got = read(
        "enable = true\naddress = '0.0.0.0:1'\nws-address = '0.0.0.0:1'\n\
         api = 'eth,debug'\ngas-cap = 21000\nevm-timeout = '1m30s'\n\
         batch-request-limit = 2\nbatch-response-max-size = 3\n\
         filter-cap = 0\nfeehistory-cap = 4\nlogs-cap = 5\n\
         block-range-cap = 6\nhttp-timeout = '7s'\nhttp-idle-timeout = '8ms'\n\
         allow-unprotected-txs = true\nmax-open-connections = 9\n\
         txfee-cap = 1.5\nenable-indexer = true",
    );
    let wanted = Settings {
        addresses: vec!["0.0.0.0:1".into()],
        limits: Limits {
            namespaces: vec!["eth".into(), "debug".into()],
            gas: 21_000,
            call_time: Duration::from_secs(90),
            filters: 0,
            fee_history: 4,
            logs: 5,
            log_blocks: 6,
            allow_unprotected_txs: true,
            ..Default::default()
        },
        server: ServerLimits {
            batch: 2,
            batch_response: 3,
            time: Duration::from_secs(7),
            idle_time: Duration::from_millis(8),
            connections: 9,
            ..Default::default()
        },
    };
    assert_eq!(got.unwrap(), wanted);

    let zero = read(
        "http-timeout = '7s'\nhttp-idle-timeout = '0s'\n\
         batch-request-limit = 0\nbatch-response-max-size = 0",
    );
    let server = zero.unwrap().server;
    assert_eq!(server.idle_time, Duration::from_secs(7));
    assert_eq!((server.batch, server.batch_response), (1000, 25_000_000));
}

#[test]
fn names_the_key_that_it_cannot_honor() {
    for line in [
        "address = 'localhost'",
        "address = 'tcp://localhost:1'",
        "ws-address = ':8546'",
        "api = 'eth,personal'",
        "api = 'eth,eth'",
        "api = ''\nenable = true",
        "gas-cap = 25000001",
        "evm-timeout = '0s'",
        "evm-timeout = 5",
        "eth-call-max-concurrent = 1",
        "batch-request-limit = -1",
        "filter-cap = -1",
        "feehistory-cap = 0",
        "logs-cap = -1",
        "block-range-cap = 'all'",
        "http-timeout = '0s'",
        "http-idle-timeout = '-1s'",
        "max-open-connections = -1",
        "some-new-key = 1",
    ] {
        let key = line.split(' ').next().unwrap();
        let error = read(line).unwrap_err();
        assert!(error.contains(key), "{line}: {error}");
    }
}
