use std::fmt;

/// A rejected transaction, with the ABCI codespace and code Go returns. The
/// code is part of the block results hash, so callers must pass it through.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct TxError {
    pub codespace: &'static str,
    pub code: u32,
    pub msg: String,
}

pub type Result<T> = std::result::Result<T, TxError>;

macro_rules! codes {
    ($($name:ident = $space:literal $code:literal;)*) => {$(
        pub(crate) fn $name(msg: impl Into<String>) -> TxError {
            TxError { codespace: $space, code: $code, msg: msg.into() }
        }
    )*};
}

codes! {
    // An error without a registered code, which Go reports as code 1.
    internal = "undefined" 1;
    tx_decode = "sdk" 2;
    unauthorized = "sdk" 4;
    unknown_request = "sdk" 6;
    invalid_address = "sdk" 7;
    insufficient_fee = "sdk" 13;
    no_signatures = "sdk" 15;
    invalid_request = "sdk" 18;
    invalid_signer = "sdk" 24;
    // A panic that Go's runTx recovers from.
    panicked = "undefined" 111222;
}

impl fmt::Display for TxError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}/{}: {}", self.codespace, self.code, self.msg)
    }
}

impl std::error::Error for TxError {}

impl From<TxError> for nibiru_node_types::Error {
    fn from(e: TxError) -> Self {
        Self::Invalid(e.to_string())
    }
}
