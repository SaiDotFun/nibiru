use nibiru_node_types as types;

/// A failure with the codespace and code that ABCI reports, or a fault in the
/// node itself, such as a corrupt record.
#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error("{log}")]
    Abci {
        codespace: &'static str,
        code: u32,
        log: String,
    },
    #[error(transparent)]
    Node(#[from] types::Error),
}
pub type Result<T> = std::result::Result<T, Error>;

impl Error {
    /// Wraps the message the way `errors.Wrap` does and keeps the code.
    pub fn context(self, message: impl std::fmt::Display) -> Self {
        match self {
            Error::Abci {
                codespace,
                code,
                log,
            } => Error::Abci {
                codespace,
                code,
                log: format!("{message}: {log}"),
            },
            node => node,
        }
    }

    pub(crate) fn corrupt(what: impl std::fmt::Display) -> Self {
        Error::Node(types::Error::Store(format!("corrupt record: {what}")))
    }
}

impl From<nibiru_node_tx::TxError> for Error {
    fn from(e: nibiru_node_tx::TxError) -> Self {
        Error::Abci {
            codespace: e.codespace,
            code: e.code,
            log: e.msg,
        }
    }
}

/// For callers whose own interface only has `nibiru_node_types::Error`.
impl From<Error> for types::Error {
    fn from(e: Error) -> Self {
        match e {
            Error::Node(e) => e,
            Error::Abci { log, .. } => types::Error::Invalid(log),
        }
    }
}

/// The registered errors of codespace `sdk` that this crate and ante return.
pub mod sdk {
    use super::Error;

    macro_rules! sdk_errors {
        ($($name:ident = $code:literal, $text:literal;)*) => {$(
            pub fn $name(message: impl std::fmt::Display) -> Error {
                Error::Abci {
                    codespace: "sdk",
                    code: $code,
                    log: format!("{message}: {}", $text),
                }
            }
        )*};
    }

    sdk_errors! {
        tx_decode = 2, "tx parse error";
        unauthorized = 4, "unauthorized";
        insufficient_funds = 5, "insufficient funds";
        unknown_request = 6, "unknown request";
        invalid_address = 7, "invalid address";
        invalid_pubkey = 8, "invalid pubkey";
        unknown_address = 9, "unknown address";
        invalid_coins = 10, "invalid coins";
        out_of_gas = 11, "out of gas";
        memo_too_large = 12, "memo too large";
        insufficient_fee = 13, "insufficient fee";
        too_many_signatures = 14, "maximum number of signatures exceeded";
        no_signatures = 15, "no signatures supplied";
        invalid_request = 18, "invalid request";
        key_not_found = 22, "key not found";
        invalid_signer = 24, "tx intended signer does not match the given signer";
        invalid_type = 29, "invalid type";
        tx_timeout_height = 30, "tx timeout height";
        unknown_extension_options = 31, "unknown extension options";
        wrong_sequence = 32, "incorrect account sequence";
        not_supported = 37, "feature not supported";
        invalid_gas_limit = 41, "invalid gas limit";
    }

    /// A Go panic, which `runTx` turns into this code.
    pub fn panicked(message: impl std::fmt::Display) -> Error {
        Error::Abci {
            codespace: "undefined",
            code: 111222,
            log: format!("{message}: panic"),
        }
    }

    /// An error Go creates without registering a code.
    pub fn internal(message: impl std::fmt::Display) -> Error {
        Error::Abci {
            codespace: "undefined",
            code: 1,
            log: message.to_string(),
        }
    }
}
