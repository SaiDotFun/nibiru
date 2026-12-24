use nibiru_bft_state::compact_database;

use crate::{Config, Result};

/// Shrinks the block database of a stopped node, whose pruned blocks otherwise
/// leave room only for new ones. Returns its size before and after, in bytes.
pub fn compact(config: &Config) -> Result<(u64, u64)> {
    let path = config.database();
    let shrink = || -> Result<_> {
        let before = std::fs::metadata(&path)?.len();
        compact_database(&path)?;
        Ok((before, std::fs::metadata(&path)?.len()))
    };
    shrink().map_err(|err| format!("{}: {err}", path.display()).into())
}

#[cfg(test)]
mod tests {
    use nibiru_bft_state::Store;

    use super::*;

    #[test]
    fn needs_a_database_that_no_node_uses() {
        let dir = tempfile::tempdir().unwrap();
        let config = Config {
            home: dir.path().into(),
            ..Default::default()
        };
        let path = config.database();
        assert!(compact(&config).is_err());
        assert!(!path.exists(), "does not make one");

        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        let store = Store::open(&path).unwrap();
        let error = compact(&config).unwrap_err().to_string();
        assert!(error.contains("stop the node"), "{error}");
        drop(store);
        crate::test_locks::released();
        let (before, after) = compact(&config).unwrap();
        assert!(0 < after && after <= before, "{before} {after}");
    }
}
