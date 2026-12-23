pub type Result<T> = std::result::Result<T, Error>;

#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
pub enum Error {
    #[error("{0}")]
    Invalid(String),
    /// The light client bisects on this error, so it has its own variant.
    #[error(
        "invalid commit: got voting power {got}, needed more than {needed}"
    )]
    NotEnoughVotingPower { got: i64, needed: i64 },
}

impl Error {
    pub(crate) fn within(self, context: impl std::fmt::Display) -> Self {
        match self {
            Self::Invalid(msg) => Self::Invalid(format!("{context}: {msg}")),
            other => other,
        }
    }
}

macro_rules! ensure {
    ($ok:expr, $($msg:tt)+) => {
        if !$ok {
            return Err($crate::Error::Invalid(format!($($msg)+)));
        }
    };
}
pub(crate) use ensure;

/// Unwraps a message field that must be present.
pub(crate) fn required<T>(field: Option<T>, name: &str) -> Result<T> {
    field.ok_or_else(|| Error::Invalid(format!("missing {name}")))
}

pub(crate) fn validate_hash(hash: &[u8], name: &str) -> Result<()> {
    ensure!(
        matches!(hash.len(), 0 | 32),
        "wrong {name}: expected 32 bytes, got {}",
        hash.len()
    );
    Ok(())
}
