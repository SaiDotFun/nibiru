//! `${NAME}` references in the config file, and the `COSMOGUARD_*` variables.

use crate::config::{parse_duration, Config, Error, Result};

/// Reads a variable. A set but empty variable counts as missing.
pub type Lookup<'a> = &'a dyn Fn(&str) -> Option<String>;

fn get(env: Lookup, name: &str) -> Option<String> {
    env(name).filter(|v| !v.is_empty())
}

/// Replaces `${NAME}`, `${NAME:-default}` and `${NAME:?message}`, except in
/// YAML comments.
pub fn interpolate(text: &str, env: Lookup) -> Result<String> {
    let bytes = text.as_bytes();
    let mut out = String::with_capacity(text.len());
    let (mut single, mut double) = (false, false);
    let (mut at, mut copied) = (0, 0);
    while at < bytes.len() {
        match bytes[at] {
            b'\'' if !double => single = !single,
            b'"' if !single => double = !double,
            b'#' if !single
                && !double
                && (at == 0 || bytes[at - 1].is_ascii_whitespace()) =>
            {
                at = match text[at..].find('\n') {
                    Some(end) => at + end,
                    None => break,
                };
            }
            b'$' if bytes.get(at + 1) == Some(&b'{') => {
                if let Some(len) = text[at + 2..].find('}') {
                    out.push_str(&text[copied..at]);
                    out.push_str(&resolve(&text[at + 2..at + 2 + len], env)?);
                    at += len + 3;
                    copied = at;
                    continue;
                }
            }
            _ => {}
        }
        at += 1;
    }
    out.push_str(&text[copied..]);
    Ok(out)
}

fn resolve(reference: &str, env: Lookup) -> Result<String> {
    let (name, default, message) =
        if let Some((name, default)) = reference.split_once(":-") {
            (name, Some(default), None)
        } else if let Some((name, message)) = reference.split_once(":?") {
            (name, None, Some(message))
        } else {
            (reference, None, None)
        };
    if name.is_empty() {
        return Err(Error::new(format!(
            "env interpolation: empty variable name in ${{{reference}}}"
        )));
    }
    match (get(env, name), default, message) {
        (Some(value), ..) => Ok(value),
        (None, Some(default), _) => Ok(default.into()),
        (None, None, Some(message)) => {
            Err(Error::new(format!("env interpolation: {name}: {message}")))
        }
        (None, None, None) => Err(Error::new(format!(
            "env interpolation: required variable {name:?} is not set"
        ))),
    }
}

/// Lets `COSMOGUARD_*` variables replace values of the file. The variables for
/// a node change the first one.
pub fn apply_overrides(config: &mut Config, env: Lookup) -> Result<()> {
    text(env, "HOST", &mut config.host);
    port(env, "RPC_PORT", &mut config.rpc_port)?;
    port(env, "LCD_PORT", &mut config.lcd_port)?;
    port(env, "GRPC_PORT", &mut config.grpc_port)?;
    flag(env, "ENABLE_EVM", &mut config.enable_evm)?;
    port(env, "EVM_RPC_PORT", &mut config.evm_rpc_port)?;
    port(env, "EVM_RPC_WS_PORT", &mut config.evm_rpc_ws_port)?;
    flag(env, "METRICS_ENABLE", &mut config.metrics.enable)?;
    port(env, "METRICS_PORT", &mut config.metrics.port)?;
    flag(env, "DASHBOARD_ENABLE", &mut config.dashboard_enabled)?;
    flag(env, "CLUSTER_ENABLE", &mut config.cluster_enabled)?;
    for name in [
        "CLUSTER_BIND_ADDR",
        "CLUSTER_DISCOVERY_MODE",
        "CLUSTER_ENCRYPTION_KEY",
    ] {
        let disabled = get(env, "COSMOGUARD_CLUSTER_ENABLE").is_some();
        config.cluster_enabled |=
            !disabled && get(env, &format!("COSMOGUARD_{name}")).is_some();
    }
    let node = &mut config.nodes[0];
    text(env, "NODE_NAME", &mut node.name);
    text(env, "NODE_HOST", &mut node.host);
    flag(env, "NODE_TLS", &mut node.tls)?;
    port(env, "NODE_RPC_PORT", &mut node.rpc_port)?;
    port(env, "NODE_LCD_PORT", &mut node.lcd_port)?;
    port(env, "NODE_GRPC_PORT", &mut node.grpc_port)?;
    port(env, "NODE_EVM_RPC_PORT", &mut node.evm_rpc_port)?;
    port(env, "NODE_EVM_RPC_WS_PORT", &mut node.evm_rpc_ws_port)?;
    text(env, "NODE_RPC_URL", &mut node.rpc_url);
    text(env, "NODE_LCD_URL", &mut node.lcd_url);
    text(env, "NODE_GRPC_URL", &mut node.grpc_url);
    text(env, "NODE_EVM_RPC_URL", &mut node.evm_rpc_url);
    text(env, "NODE_EVM_RPC_WS_URL", &mut node.evm_rpc_ws_url);
    for name in ["HOST", "TYPE", "REFRESH_INTERVAL"] {
        let name = format!("COSMOGUARD_DISCOVERY_{name}");
        if let Some(value) = get(env, &name) {
            if name.ends_with("INTERVAL") {
                parse_duration(&value)
                    .map_err(|e| Error::new(format!("{name}: {e}")))?;
            }
            node.discovery = Some(serde_yaml::Value::Null);
        }
    }
    Ok(())
}

fn text(env: Lookup, name: &str, into: &mut String) {
    if let Some(value) = get(env, &format!("COSMOGUARD_{name}")) {
        *into = value.trim().into();
    }
}

fn port(env: Lookup, name: &str, into: &mut i64) -> Result<()> {
    let name = format!("COSMOGUARD_{name}");
    if let Some(value) = get(env, &name) {
        *into = value.parse().map_err(|e| {
            Error::new(format!("{name}: invalid integer {value:?}: {e}"))
        })?;
        if !(1..=65535).contains(into) {
            return Err(Error::new(format!(
                "{name}: port {into} out of range (want 1..65535)"
            )));
        }
    }
    Ok(())
}

fn flag(env: Lookup, name: &str, into: &mut bool) -> Result<()> {
    let name = format!("COSMOGUARD_{name}");
    if let Some(value) = get(env, &name) {
        *into = match value.trim().to_lowercase().as_str() {
            "1" | "t" | "true" | "yes" | "y" | "on" => true,
            "0" | "f" | "false" | "no" | "n" | "off" => false,
            _ => {
                return Err(Error::new(format!(
                    "{name}: invalid boolean {value:?} (want 1/0, true/false, \
                     yes/no, on/off, y/n)"
                )))
            }
        };
    }
    Ok(())
}
