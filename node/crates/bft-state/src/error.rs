pub type Result<T> = std::result::Result<T, Error>;

#[derive(Debug, thiserror::Error)]
pub enum Error {
    /// The block, or what the application returned, breaks a rule.
    #[error("{0}")]
    Invalid(String),
    #[error(transparent)]
    Types(#[from] nibiru_bft_types::Error),
    /// The application failed, so the node must stop.
    #[error("application: {0}")]
    App(#[from] nibiru_node_types::Error),
    #[error("block database: {0}")]
    Db(#[from] redb::Error),
    #[error("block database holds a bad {what}: {reason}")]
    Corrupt { what: &'static str, reason: String },
}

/// redb has one error type for each kind of call.
macro_rules! from_redb {
    ($($kind:ident),+) => {
        $(impl From<redb::$kind> for Error {
            fn from(err: redb::$kind) -> Self {
                Self::Db(err.into())
            }
        })+
    };
}
from_redb!(
    DatabaseError,
    TransactionError,
    TableError,
    StorageError,
    CommitError,
    CompactionError
);

macro_rules! ensure {
    ($ok:expr, $($msg:tt)+) => {
        if !$ok {
            return Err($crate::Error::Invalid(format!($($msg)+)));
        }
    };
}
pub(crate) use ensure;
