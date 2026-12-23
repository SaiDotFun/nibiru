use std::path::Path;
use std::time::Duration;

use nibiru_node_fees::{MinGasPrice, U256};
use serde::de::{DeserializeOwned, Error as _};
use serde::{Deserialize, Deserializer};

use crate::Result;

/// The settings of the node, with Go's names. Any other setting is an error, so
/// that nobody believes it has an effect. A missing setting or file has the
/// default of a Go node.
#[derive(Debug, Default, PartialEq)]
pub struct Config {
    pub bft: BftConfig,
    pub app: AppConfig,
}

/// `config/config.toml`.
#[derive(Debug, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct BftConfig {
    /// The node's name, which `status` shows.
    #[serde(deserialize_with = "name")]
    pub moniker: String,
    pub rpc: Rpc,
    /// With this section the node follows its peers. Without it, the node makes
    /// the blocks of a localnet alone.
    pub p2p: Option<P2p>,
    pub consensus: Consensus,
}

#[derive(Debug, Deserialize, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct P2p {
    #[serde(default = "p2p_laddr", deserialize_with = "address")]
    pub laddr: String,
    /// `ID@HOST:PORT`, separated by commas.
    #[serde(deserialize_with = "peers")]
    pub persistent_peers: String,
}

fn p2p_laddr() -> String {
    "0.0.0.0:26656".into()
}

#[derive(Debug, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct Rpc {
    #[serde(deserialize_with = "address")]
    pub laddr: String,
}

#[derive(Debug, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct Consensus {
    /// The time from one block to the next, unless the application sets it.
    /// A follower does not use it.
    #[serde(deserialize_with = "duration")]
    pub timeout_commit: Duration,
}

/// `config/app.toml`.
#[derive(Debug, Default, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields, rename_all = "kebab-case")]
pub struct AppConfig {
    #[serde(deserialize_with = "prices")]
    pub minimum_gas_prices: Vec<MinGasPrice>,
    pub grpc: Grpc,
    pub api: Api,
    pub json_rpc: nibiru_node_eth_rpc::Settings,
}

/// One struct for each server, because each has its own default address.
macro_rules! server {
    ($name:ident, $address:literal) => {
        #[derive(Debug, Deserialize, PartialEq)]
        #[serde(default, deny_unknown_fields)]
        pub struct $name {
            #[serde(deserialize_with = "address")]
            pub address: String,
        }

        impl Default for $name {
            fn default() -> Self {
                Self {
                    address: $address.into(),
                }
            }
        }
    };
}

server!(Grpc, "0.0.0.0:9900");
server!(Api, "localhost:1317");

impl Default for BftConfig {
    fn default() -> Self {
        Self {
            moniker: "anonymous".into(),
            rpc: Rpc::default(),
            p2p: None,
            consensus: Consensus::default(),
        }
    }
}

impl Default for Rpc {
    fn default() -> Self {
        Self {
            laddr: "127.0.0.1:26657".into(),
        }
    }
}

impl Default for Consensus {
    fn default() -> Self {
        Self {
            timeout_commit: Duration::from_secs(1),
        }
    }
}

impl Config {
    pub fn load(home: &Path) -> Result<Self> {
        Ok(Self {
            bft: read(&home.join("config/config.toml"))?,
            app: read(&home.join("config/app.toml"))?,
        })
    }
}

fn read<T: DeserializeOwned + Default>(path: &Path) -> Result<T> {
    let text = match std::fs::read_to_string(path) {
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            return Ok(T::default())
        }
        text => text.map_err(|e| format!("{}: {e}", path.display()))?,
    };
    Ok(toml::from_str(&text).map_err(|e| format!("{}: {e}", path.display()))?)
}

fn name<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> std::result::Result<String, D::Error> {
    let name = String::deserialize(deserializer)?;
    match name.trim() {
        "" => Err(D::Error::custom("the name is empty")),
        _ => Ok(name),
    }
}

fn peers<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> std::result::Result<String, D::Error> {
    let peers = String::deserialize(deserializer)?;
    if peers.trim().is_empty() {
        return Err(D::Error::custom("persistent_peers is empty"));
    }
    Ok(peers)
}

/// `host:port`, also after `tcp://` as Go writes some of them.
fn address<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> std::result::Result<String, D::Error> {
    let text = String::deserialize(deserializer)?;
    let address = text.strip_prefix("tcp://").unwrap_or(&text);
    let port = address
        .rsplit_once(':')
        .map(|(_, port)| port.parse::<u16>());
    if address.contains('/') || !matches!(port, Some(Ok(_))) {
        return Err(D::Error::custom(format!("{text:?} is not HOST:PORT")));
    }
    Ok(address.into())
}

/// Go writes durations like `1m30s`.
fn duration<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> std::result::Result<Duration, D::Error> {
    let text = String::deserialize(deserializer)?;
    humantime::parse_duration(&text).map_err(D::Error::custom)
}

/// Like `0.025unibi,1other`. A price of zero is no price, as in Go.
fn prices<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> std::result::Result<Vec<MinGasPrice>, D::Error> {
    let text = String::deserialize(deserializer)?;
    let mut prices = Vec::new();
    for item in text.split(',').map(str::trim).filter(|s| !s.is_empty()) {
        let price = price(item).ok_or_else(|| {
            D::Error::custom(format!("{item:?} is not a price like 0.025unibi"))
        })?;
        if !price.price_e18.is_zero() {
            prices.push(price);
        }
    }
    Ok(prices)
}

fn price(text: &str) -> Option<MinGasPrice> {
    let at = text.find(|c: char| !c.is_ascii_digit() && c != '.')?;
    let (number, denom) = text.split_at(at);
    let (whole, fraction) = number.split_once('.').unwrap_or((number, "0"));
    if whole.is_empty() || fraction.is_empty() || fraction.len() > 18 {
        return None;
    }
    Some(MinGasPrice {
        denom: denom.into(),
        price_e18: format!("{whole}{fraction:0<18}").parse::<U256>().ok()?,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn load(config: &str, app: &str) -> Result<Config> {
        let home = tempfile::tempdir()?;
        std::fs::create_dir(home.path().join("config"))?;
        std::fs::write(home.path().join("config/config.toml"), config)?;
        std::fs::write(home.path().join("config/app.toml"), app)?;
        Config::load(home.path())
    }

    #[test]
    fn reads_the_settings_with_the_names_of_go() {
        let config = load(
            "moniker = 'solo'\n[rpc]\nladdr = 'tcp://0.0.0.0:1'\n\
             [p2p]\npersistent_peers = 'ab@localhost:6'\n\
             [consensus]\ntimeout_commit = '1m5s'",
            "minimum-gas-prices = '0.025unibi,0other, 3ibc/A1'\n\
             [grpc]\naddress = 'localhost:2'\n\
             [api]\naddress = 'tcp://localhost:3'\n\
             [json-rpc]\nenable = true\naddress = '[::1]:4'\n\
             ws-address = '[::1]:5'\napi = 'eth,debug'",
        )
        .unwrap();
        assert_eq!(config.bft.moniker, "solo");
        assert_eq!(config.bft.rpc.laddr, "0.0.0.0:1");
        let p2p = P2p {
            laddr: "0.0.0.0:26656".into(),
            persistent_peers: "ab@localhost:6".into(),
        };
        assert_eq!(config.bft.p2p, Some(p2p));
        assert_eq!(config.bft.consensus.timeout_commit, Duration::from_secs(65));
        assert_eq!(config.app.grpc.address, "localhost:2");
        assert_eq!(config.app.api.address, "localhost:3");
        assert_eq!(config.app.json_rpc.addresses, ["[::1]:4", "[::1]:5"]);
        let price = |denom: &str, e18: u64| MinGasPrice {
            denom: denom.into(),
            price_e18: U256::from(e18),
        };
        let prices = [
            price("unibi", 25_000_000_000_000_000),
            price("ibc/A1", 3_000_000_000_000_000_000),
        ];
        assert_eq!(config.app.minimum_gas_prices, prices);

        let nothing = tempfile::tempdir().unwrap();
        let default = Config::load(nothing.path()).unwrap();
        assert_eq!(default, Config::default());
    }

    #[test]
    fn names_the_setting_that_it_cannot_use() {
        for (config, app, why) in [
            ("[p2p]\nladdr = '0.0.0.0:1'", "", "`persistent_peers`"),
            ("[p2p]\npersistent_peers = ' '", "", "persistent_peers"),
            ("[p2p]\npex = true", "", "`pex`"),
            ("moniker = ' '", "", "moniker"),
            ("[rpc]\nladdr = 'unix:///a.sock'", "", "HOST:PORT"),
            ("[rpc]\nladdr = 'localhost'", "", "HOST:PORT"),
            ("[consensus]\ntimeout_commit = '1'", "", "timeout_commit"),
            ("", "pruning = 'nothing'", "`pruning`"),
            ("", "[api]\nenable = false", "`enable`"),
            ("", "[json-rpc]\napi = 'eth,personal'", "personal"),
            ("", "minimum-gas-prices = '.5unibi'", "0.025unibi"),
            ("", "minimum-gas-prices = '5'", "0.025unibi"),
        ] {
            let error = load(config, app).unwrap_err().to_string();
            assert!(error.contains(why), "{config}{app}: {error}");
            assert!(error.contains(".toml"), "{error}");
        }
    }
}
