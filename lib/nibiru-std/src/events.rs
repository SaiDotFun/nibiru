//! Build ordered CosmWasm events with one value per attribute key.

use cosmwasm_std::{Attribute, Event, Response, StdError};
use thiserror::Error;

/// An invalid contract event attribute.
#[derive(Debug, Error, PartialEq, Eq)]
pub enum EventAttributeError {
    #[error("event attribute key must not be empty")]
    EmptyKey,
    #[error("event attribute keys beginning with an underscore are reserved")]
    ReservedKey,
    #[error("event attribute value must not be empty")]
    EmptyValue,
}

impl From<EventAttributeError> for StdError {
    fn from(error: EventAttributeError) -> Self {
        Self::generic_err(error.to_string())
    }
}

/// A nonempty contract event attribute key that has no reserved prefix.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct EventAttributeKey(String);

impl EventAttributeKey {
    /// Trims surrounding whitespace and validates the key.
    pub fn new(key: impl AsRef<str>) -> Result<Self, EventAttributeError> {
        let key = key.as_ref().trim();
        if key.is_empty() {
            return Err(EventAttributeError::EmptyKey);
        }
        if key.starts_with('_') {
            return Err(EventAttributeError::ReservedKey);
        }
        Ok(Self(key.to_owned()))
    }
}

/// A nonempty contract event attribute value.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct EventAttributeValue(String);

impl EventAttributeValue {
    /// Trims surrounding whitespace and validates the value.
    pub fn new(value: impl AsRef<str>) -> Result<Self, EventAttributeError> {
        let value = value.as_ref().trim();
        if value.is_empty() {
            return Err(EventAttributeError::EmptyValue);
        }
        Ok(Self(value.to_owned()))
    }
}

/// Ordered attributes for one contract event.
///
/// Replacing a value keeps the key in its original position. Key comparisons
/// are case sensitive.
///
/// ```
/// use cosmwasm_std::Empty;
/// use nibiru_std::events::{EventAttributeKey, EventAttributeValue, EventAttributes};
///
/// let mut attributes = EventAttributes::new();
/// attributes.set(EventAttributeKey::new("action")?, EventAttributeValue::new("transfer")?);
/// let response = attributes.into_response::<Empty>();
/// # Ok::<(), nibiru_std::events::EventAttributeError>(())
/// ```
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct EventAttributes {
    entries: Vec<(EventAttributeKey, EventAttributeValue)>,
}

impl EventAttributes {
    /// Creates an empty collection.
    pub fn new() -> Self {
        Self::default()
    }

    /// Inserts a new key or replaces its value in place.
    pub fn set(&mut self, key: EventAttributeKey, value: EventAttributeValue) {
        if let Some((_, stored_value)) = self
            .entries
            .iter_mut()
            .find(|(stored_key, _)| *stored_key == key)
        {
            *stored_value = value;
        } else {
            self.entries.push((key, value));
        }
    }

    /// Creates a response whose main `wasm` event uses these attributes.
    pub fn into_response<T>(self) -> Response<T> {
        Response::new().add_attributes(self.into_attributes())
    }

    /// Creates a custom CosmWasm event with these attributes.
    pub fn into_event(self, ty: impl Into<String>) -> Event {
        Event::new(ty).add_attributes(self.into_attributes())
    }

    fn into_attributes(self) -> impl Iterator<Item = Attribute> {
        self.entries
            .into_iter()
            .map(|(key, value)| Attribute::new(key.0, value.0))
    }
}

#[cfg(test)]
mod tests {
    use cosmwasm_std::{attr, to_json_binary, Empty, StdResult};
    use serde_json::json;

    use super::*;

    #[test]
    fn rejects_empty_and_reserved_attributes_after_trimming() {
        assert_eq!(
            EventAttributeKey::new(" \t"),
            Err(EventAttributeError::EmptyKey),
        );
        assert_eq!(
            EventAttributeKey::new(" \t_contract_address"),
            Err(EventAttributeError::ReservedKey),
        );
        assert_eq!(
            EventAttributeValue::new("\u{2003} "),
            Err(EventAttributeError::EmptyValue),
        );
    }

    #[test]
    fn replaces_normalized_keys_in_place_with_case_sensitive_matching(
    ) -> StdResult<()> {
        let mut attributes = EventAttributes::new();
        attributes.set(
            EventAttributeKey::new(" label ")?,
            EventAttributeValue::new("first")?,
        );
        attributes.set(
            EventAttributeKey::new("other")?,
            EventAttributeValue::new("middle")?,
        );
        attributes.set(
            EventAttributeKey::new("label")?,
            EventAttributeValue::new(" second ")?,
        );
        attributes.set(
            EventAttributeKey::new("Label")?,
            EventAttributeValue::new("distinct")?,
        );

        let custom_event = attributes.clone().into_event("example");
        let response =
            attributes.into_response::<Empty>().add_event(custom_event);
        assert_eq!(
            response.attributes,
            [
                attr("label", "second"),
                attr("other", "middle"),
                attr("Label", "distinct"),
            ],
        );
        assert_eq!(response.events[0].attributes, response.attributes);

        let encoded: serde_json::Value =
            serde_json::from_slice(to_json_binary(&response)?.as_slice())
                .unwrap();
        let pairs = json!([
            {"key": "label", "value": "second"},
            {"key": "other", "value": "middle"},
            {"key": "Label", "value": "distinct"},
        ]);
        assert_eq!(encoded["attributes"], pairs);
        assert_eq!(
            encoded["events"],
            json!([{"type": "example", "attributes": pairs}]),
        );
        Ok(())
    }
}
