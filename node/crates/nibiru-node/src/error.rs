use nibiru_node_fees as fees;
use nibiru_node_tx::TxError;
use nibiru_node_types as types;
use nibiru_node_wasm_host as wasm;

/// Why a transaction or query failed.
#[derive(Clone, Debug, thiserror::Error)]
pub enum Error {
    /// An answer for the caller, with the codespace and code Go returns.
    #[error("{log}")]
    Abci {
        codespace: String,
        code: u32,
        log: String,
    },
    #[error("out of gas")]
    OutOfGas,
    /// A fault of this node, such as a corrupt record. In a block the node must
    /// stop, because going on could give another result than other nodes have.
    #[error("{0}")]
    Node(String),
}
pub type Result<T> = std::result::Result<T, Error>;

impl Error {
    /// Prefixes the message as `errors.Wrap` does and keeps the code.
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
            Error::Node(log) => Error::Node(format!("{message}: {log}")),
            Error::OutOfGas => Error::OutOfGas,
        }
    }
}

impl From<types::Error> for Error {
    fn from(e: types::Error) -> Self {
        wasm::Error::from(e).into()
    }
}

impl From<fees::Error> for Error {
    fn from(e: fees::Error) -> Self {
        wasm::Error::from(e).into()
    }
}

impl From<TxError> for Error {
    fn from(e: TxError) -> Self {
        fees::Error::from(e).into()
    }
}

impl From<wasm::Error> for Error {
    fn from(e: wasm::Error) -> Self {
        let log = e.to_string();
        match e {
            wasm::Error::OutOfGas => Error::OutOfGas,
            wasm::Error::Abci {
                codespace, code, ..
            } => Error::Abci {
                codespace,
                code,
                log,
            },
            wasm::Error::Panic(log) => fees::sdk::panicked(log).into(),
            wasm::Error::Store(log) => Error::Node(log),
        }
    }
}

/// Whether a contract call failed with an error of the contract or its VM.
pub(crate) fn execute_failed(error: &wasm::Error) -> bool {
    let failed = &wasm::wasm::EXECUTE_FAILED;
    matches!(error, wasm::Error::Abci { codespace, code, .. }
        if codespace == failed.codespace && *code == failed.code)
}
