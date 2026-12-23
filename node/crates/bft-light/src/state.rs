use std::sync::{Arc, Mutex, PoisonError};
use std::time::{SystemTime, UNIX_EPOCH};

use nibiru_bft_statesync::{ProviderError, StateProvider};
use nibiru_bft_types::{Commit, State, Time};

use crate::{Client, Error, VerifyError};

/// Gives state sync the state that a [`Client`] verified.
pub struct TrustedStates {
    /// Shared with a call that state sync gave up on, until that call ends.
    client: Arc<Mutex<Client>>,
    initial_height: i64,
}

impl TrustedStates {
    /// `initial_height` is the one in the genesis file.
    pub fn new(client: Client, initial_height: i64) -> Self {
        Self {
            client: Arc::new(Mutex::new(client)),
            initial_height,
        }
    }
}

impl StateProvider for TrustedStates {
    async fn state_at(
        &mut self,
        height: i64,
    ) -> Result<(State, Commit), ProviderError> {
        let (client, initial_height) =
            (self.client.clone(), self.initial_height);
        let ask = move || {
            let mut client =
                client.lock().unwrap_or_else(PoisonError::into_inner);
            client.state(height, initial_height, now())
        };
        tokio::task::spawn_blocking(ask)
            .await
            .map_err(|err| ProviderError::Fatal(err.into()))?
            .map_err(ProviderError::from)
    }
}

impl From<Error> for ProviderError {
    fn from(err: Error) -> Self {
        match err {
            // No other snapshot would help.
            Error::NoWitnesses
            | Error::Attack { .. }
            | Error::Verify {
                reason: VerifyError::Expired,
                ..
            } => Self::Fatal(err.into()),
            err => Self::Unavailable(err.into()),
        }
    }
}

pub(crate) fn now() -> Time {
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default();
    Time::from_unix_nanos(i64::try_from(now.as_nanos()).unwrap_or(i64::MAX))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::client::tests::{chain, client, node};

    #[tokio::test]
    async fn an_expired_client_ends_the_sync() {
        // These blocks are from 2023.
        let node = node("a", chain(30, None));
        let client = client(20, &[&node, &node]).unwrap();
        let result = TrustedStates::new(client, 1).state_at(25).await;
        assert!(matches!(result, Err(ProviderError::Fatal(_))));
    }

    #[test]
    fn another_snapshot_may_help_if_a_block_is_missing() {
        let missing = Error::Provider(crate::ProviderError::HeightTooHigh);
        assert!(matches!(missing.into(), ProviderError::Unavailable(_)));
        assert!(matches!(
            ProviderError::from(Error::Unconfirmed(5)),
            ProviderError::Unavailable(_)
        ));
        assert!(matches!(
            ProviderError::from(Error::NoWitnesses),
            ProviderError::Fatal(_)
        ));
    }
}
