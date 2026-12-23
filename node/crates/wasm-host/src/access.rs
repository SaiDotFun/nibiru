//! Who may store, instantiate and change code.

use crate::address;
use crate::error::{sdk, wasm, Error, Result};
use crate::proto::{AccessConfig, AccessType};

const MAX_ADDRESSES: usize = 50;

/// The rules for one message, chosen by its sender.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(crate) enum Policy {
    #[default]
    Default,
    /// The governance authority may do anything.
    Gov,
    /// Sub-messages of a contract that governance instantiated may instantiate
    /// any code.
    GovInstantiate,
}

impl Policy {
    pub fn can_instantiate(
        self,
        config: &AccessConfig,
        actor: &[u8],
    ) -> Result<bool> {
        Ok(self != Self::Default || config.allows(actor)?)
    }

    pub fn can_modify(self, admin: &str, actor: &[u8]) -> bool {
        self == Self::Gov
            || (!admin.is_empty() && admin == address::encode(actor))
    }

    pub fn for_instantiate_messages(self) -> Self {
        if self == Self::Default {
            self
        } else {
            Self::GovInstantiate
        }
    }

    pub fn for_migrate_messages(self) -> Self {
        if self == Self::Gov {
            Self::Default
        } else {
            self
        }
    }
}

impl AccessType {
    /// The configuration this default permission gives `creator`.
    pub(crate) fn with(self, creator: &[u8]) -> Result<AccessConfig> {
        let addresses = match self {
            Self::Unspecified => {
                return Err(Error::Panic("unsupported access type".into()))
            }
            Self::Nobody | Self::Everybody => vec![],
            Self::AnyOfAddresses => vec![address::encode(creator).into()],
        };
        Ok(AccessConfig {
            permission: self as i32,
            addresses,
        })
    }

    fn is_subset(self, of: Self) -> bool {
        match of {
            Self::Everybody => self != Self::Unspecified,
            Self::Nobody => self == Self::Nobody,
            Self::AnyOfAddresses => {
                matches!(self, Self::Nobody | Self::AnyOfAddresses)
            }
            Self::Unspecified => false,
        }
    }

    pub(crate) fn name(self) -> &'static str {
        match self {
            Self::Unspecified => "Unspecified",
            Self::Nobody => "Nobody",
            Self::Everybody => "Everybody",
            Self::AnyOfAddresses => "AnyOfAddresses",
        }
    }
}

impl AccessConfig {
    pub(crate) fn allows(&self, actor: &[u8]) -> Result<bool> {
        match self.permission() {
            AccessType::Nobody => Ok(false),
            AccessType::Everybody => Ok(true),
            AccessType::AnyOfAddresses => {
                Ok(self.addresses.contains(&address::encode(actor).into()))
            }
            AccessType::Unspecified => Err(Error::Panic("unknown type".into())),
        }
    }

    pub(crate) fn is_subset(&self, of: &Self) -> bool {
        let (own, of_type) = (self.permission(), of.permission());
        if of_type == AccessType::AnyOfAddresses {
            return own == AccessType::Nobody
                || own == AccessType::AnyOfAddresses
                    && self.addresses.iter().all(|a| of.addresses.contains(a));
        }
        own.is_subset(of_type)
    }

    pub(crate) fn is_permission_subset(&self, of: AccessType) -> bool {
        self.permission().is_subset(of)
    }

    pub(crate) fn validate(&self) -> Result<()> {
        validate_type(self.permission)?;
        if self.permission() == AccessType::AnyOfAddresses {
            validate_addresses(&self.addresses)
                .map_err(|e| e.wrap("addresses"))?;
        }
        Ok(())
    }
}

pub(crate) fn validate_type(permission: i32) -> Result<()> {
    match AccessType::try_from(permission) {
        Ok(AccessType::Unspecified) => Err(wasm::EMPTY.wrap("type")),
        Ok(_) => Ok(()),
        Err(_) => Err(wasm::INVALID.wrap("unknown type: \"Unspecified\"")),
    }
}

pub(crate) fn validate_addresses(addresses: &[Vec<u8>]) -> Result<()> {
    if addresses.is_empty() {
        return Err(wasm::EMPTY.wrap("addresses"));
    }
    if addresses.len() > MAX_ADDRESSES {
        return Err(sdk::INVALID_REQUEST
            .wrap("total number of addresses is greater than 50"));
    }
    let mut seen = std::collections::BTreeSet::new();
    for text in addresses {
        let address = address::decode_bytes(text).map_err(|e| {
            let text = String::from_utf8_lossy(text);
            Error::undefined(e).wrap(format!("address: {text}"))
        })?;
        if !seen.insert(address) {
            return Err(wasm::DUPLICATE.wrap("duplicate addresses"));
        }
    }
    Ok(())
}
