//! Errors that carry the ABCI codespace and code. Contracts see both in
//! replies and query results, so they are part of consensus.

use std::borrow::Cow;

use nibiru_std::cw::SystemError;

pub type Result<T, E = Error> = std::result::Result<T, E>;

#[derive(Clone, Debug, thiserror::Error)]
pub enum Error {
    /// Unwinds to the nearest sub-message with its own gas limit, or fails the
    /// transaction. `reply_on` never catches it.
    #[error("out of gas")]
    OutOfGas,
    /// An ordinary failure, which a sub-message reply can catch.
    #[error("{}{message}", Contexts(contexts))]
    Abci {
        codespace: String,
        code: u32,
        message: String,
        /// What the failure passed through, innermost first. Joined only when
        /// shown, because every calling contract adds to them.
        contexts: Vec<Cow<'static, str>>,
        /// Set when a contract may see the unredacted query error.
        system: Option<Box<SystemError>>,
    },
    /// Fails the whole transaction. `reply_on` never catches it.
    #[error("panic: {0}")]
    Panic(String),
    /// This node's state store or code files failed. It must stop, because
    /// continuing could give a different result from other nodes. It passes
    /// through every calling contract.
    #[error("store: {0}")]
    Store(String),
}

struct Contexts<'a>(&'a [Cow<'static, str>]);

impl std::fmt::Display for Contexts<'_> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        self.0
            .iter()
            .rev()
            .try_for_each(|context| write!(f, "{context}: "))
    }
}

impl Error {
    pub fn new(codespace: &str, code: u32, message: impl Into<String>) -> Self {
        Self::Abci {
            codespace: codespace.into(),
            code,
            message: message.into(),
            contexts: vec![],
            system: None,
        }
    }

    /// An error without a registered code.
    pub fn undefined(message: impl Into<String>) -> Self {
        Self::new("undefined", 1, message)
    }

    pub(crate) fn is(&self, registered: &Code) -> bool {
        matches!(self, Self::Abci { codespace, code, .. }
            if codespace == registered.codespace && *code == registered.code)
    }

    /// Prefixes the message as `errorsmod.Wrap` does.
    pub fn wrap(mut self, context: impl Into<Cow<'static, str>>) -> Self {
        if let Self::Abci { contexts, .. } = &mut self {
            contexts.push(context.into());
        }
        self
    }

    pub(crate) fn with_system(mut self, error: SystemError) -> Self {
        if let Self::Abci { system, .. } = &mut self {
            *system = Some(Box::new(error));
        }
        self
    }

    /// What a contract may learn about a failure. `None` means the failure
    /// must not reach a contract.
    pub(crate) fn redacted(&self) -> Option<String> {
        match self {
            Self::Abci {
                codespace, code, ..
            } => Some(format!("codespace: {codespace}, code: {code}")),
            _ => None,
        }
    }
}

impl From<nibiru_node_types::Error> for Error {
    fn from(error: nibiru_node_types::Error) -> Self {
        use nibiru_node_types::Error as E;
        match error {
            E::OutOfGas { .. } => Self::OutOfGas,
            E::Store(_) | E::Pruned(_) => Self::Store(error.to_string()),
            E::Unauthorized(m) => sdk::UNAUTHORIZED.wrap(m),
            E::Invalid(m) => sdk::INVALID_REQUEST.wrap(m),
            E::Unsupported(m) => sdk::UNKNOWN_REQUEST.wrap(m),
        }
    }
}

impl From<nibiru_node_fees::Error> for Error {
    fn from(error: nibiru_node_fees::Error) -> Self {
        match error {
            nibiru_node_fees::Error::Abci {
                codespace,
                code,
                log,
            } => Self::new(codespace, code, log),
            nibiru_node_fees::Error::Node(error) => error.into(),
        }
    }
}

/// Loses the code and the kind of most errors. Call [`crate::WasmHost`]
/// directly for results that go into a block, not through `Module`.
impl From<Error> for nibiru_node_types::Error {
    fn from(error: Error) -> Self {
        match error {
            Error::OutOfGas => Self::OutOfGas { used: 0, limit: 0 },
            Error::Store(m) => Self::Store(m),
            Error::Abci {
                ref codespace,
                code,
                ..
            } if codespace == "sdk" && code == sdk::UNAUTHORIZED.code => {
                Self::Unauthorized(error.to_string())
            }
            _ => Self::Invalid(error.to_string()),
        }
    }
}

/// A registered error: `errorsmod.Register(codespace, code, text)`.
pub struct Code {
    pub codespace: &'static str,
    pub code: u32,
    pub text: &'static str,
}

impl Code {
    pub fn error(&self) -> Error {
        Error::new(self.codespace, self.code, self.text)
    }

    pub fn wrap(&self, context: impl Into<Cow<'static, str>>) -> Error {
        self.error().wrap(context)
    }
}

macro_rules! codes {
    ($module:ident, $space:literal, $($name:ident = $code:literal $text:literal;)*) => {
        pub mod $module {
            use super::Code;
            $(pub const $name: Code =
                Code { codespace: $space, code: $code, text: $text };)*
        }
    };
}

codes! { sdk, "sdk",
    UNAUTHORIZED = 4 "unauthorized";
    INSUFFICIENT_FUNDS = 5 "insufficient funds";
    UNKNOWN_REQUEST = 6 "unknown request";
    INVALID_ADDRESS = 7 "invalid address";
    INVALID_COINS = 10 "invalid coins";
    OUT_OF_GAS = 11 "out of gas";
    INVALID_REQUEST = 18 "invalid request";
    NOT_FOUND = 38 "not found";
}

codes! { wasm, "wasm",
    CREATE_FAILED = 2 "create wasm contract failed";
    ACCOUNT_EXISTS = 3 "contract account already exists";
    INSTANTIATE_FAILED = 4 "instantiate wasm contract failed";
    EXECUTE_FAILED = 5 "execute wasm contract failed";
    QUERY_FAILED = 9 "query wasm contract failed";
    INVALID_MSG = 10 "invalid CosmosMsg from the contract";
    MIGRATION_FAILED = 11 "migrate wasm contract failed";
    EMPTY = 12 "empty";
    LIMIT = 13 "exceeds limit";
    INVALID = 14 "invalid";
    DUPLICATE = 15 "duplicate";
    PIN_FAILED = 18 "pinning contract failed";
    UNPIN_FAILED = 19 "unpinning contract failed";
    UNKNOWN_MSG = 20 "unknown message from the contract";
    INVALID_EVENT = 21 "invalid event";
    NO_SUCH_CONTRACT = 22 "no such contract";
    QUERY_STACK = 27 "max query stack size exceeded";
    NO_SUCH_CODE = 28 "no such code";
}

pub(crate) fn no_such_contract(addr: &str) -> Error {
    wasm::NO_SUCH_CONTRACT
        .wrap(format!("address {addr}"))
        .with_system(SystemError::NoSuchContract { addr: addr.into() })
}

pub(crate) fn no_such_code(code_id: u64) -> Error {
    wasm::NO_SUCH_CODE
        .wrap(format!("code id {code_id}"))
        .with_system(SystemError::NoSuchCode { code_id })
}
