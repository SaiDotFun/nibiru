//! CORS answers, and the origins that may open a WebSocket.

use std::time::Duration;

use hyper::header::{self, HeaderMap, HeaderName, HeaderValue};
use hyper::{Method, StatusCode};

use crate::config::{Cors, Error, Result};
use crate::glob::Glob;

/// Exact origins and globs, in lower case.
pub struct Origins {
    all: bool,
    globs: Vec<Glob>,
}

impl Origins {
    pub fn new(patterns: &[String]) -> Result<Self> {
        Ok(Self {
            all: patterns.iter().any(|p| p == "*"),
            globs: patterns
                .iter()
                .filter(|p| *p != "*")
                .map(|p| match p.to_lowercase() {
                    p if p.contains(['*', '?', '[']) => Glob::new(&p, "/."),
                    p => Ok(Glob::Exact(p)),
                })
                .collect::<Result<_>>()?,
        })
    }

    /// `host` is the one that the request went to. Its own pages may always
    /// call it, and so may clients that are not browsers.
    pub fn allow(&self, origin: Option<&HeaderValue>, host: &str) -> bool {
        let Some(origin) = origin.filter(|o| !o.is_empty()) else {
            return true;
        };
        let origin = origin.to_str().unwrap_or("").to_lowercase();
        let from = origin
            .split_once("://")
            .map(|(_, rest)| rest.split(['/', '?', '#']).next().unwrap_or(""))
            .map(|a| a.rsplit('@').next().unwrap_or(a));
        match from {
            None | Some("") => false,
            Some(from) => {
                self.all
                    || from == host.to_lowercase()
                    || self.globs.iter().any(|g| g.matches(&origin))
            }
        }
    }
}

const ANSWERS: [HeaderName; 6] = [
    header::ACCESS_CONTROL_ALLOW_ORIGIN,
    header::ACCESS_CONTROL_ALLOW_CREDENTIALS,
    header::ACCESS_CONTROL_ALLOW_METHODS,
    header::ACCESS_CONTROL_ALLOW_HEADERS,
    header::ACCESS_CONTROL_EXPOSE_HEADERS,
    header::ACCESS_CONTROL_MAX_AGE,
];

/// Replaces the CORS headers of the upstream with those of the config.
pub struct CorsPolicy {
    origins: Origins,
    methods: HeaderValue,
    headers: Option<HeaderValue>,
    expose: Option<HeaderValue>,
    max_age: Option<HeaderValue>,
    credentials: bool,
}

impl CorsPolicy {
    /// `None` when CORS is off. The upstream's headers then stay.
    pub fn new(config: &Cors) -> Result<Option<Self>> {
        if !config.enable {
            return Ok(None);
        }
        let list = |name: &str, items: &[String]| match items.join(", ") {
            text if text.is_empty() => Ok(None),
            text => HeaderValue::from_str(&text)
                .map(Some)
                .map_err(|e| Error::new(format!("cors.{name}: {e}"))),
        };
        let round_up = Duration::from_nanos(999_999_999);
        let max_age = config.max_age.saturating_add(round_up).as_secs();
        Ok(Some(Self {
            origins: Origins::new(&config.allowed_origins)
                .map_err(|e| e.at("cors"))?,
            methods: list("allowedMethods", &config.allowed_methods)?
                .unwrap_or(HeaderValue::from_static("GET, POST, OPTIONS")),
            headers: list("allowedHeaders", &config.allowed_headers)?,
            expose: list("exposeHeaders", &config.expose_headers)?,
            max_age: (max_age > 0).then(|| max_age.into()),
            credentials: config.credentials,
        }))
    }

    /// The answer to a preflight request.
    pub fn preflight(
        &self,
        method: &Method,
        request: &HeaderMap,
    ) -> Option<(StatusCode, HeaderMap)> {
        if method != Method::OPTIONS
            || request
                .get(header::ACCESS_CONTROL_REQUEST_METHOD)
                .is_none_or(|v| v.is_empty())
        {
            return None;
        }
        let mut headers = HeaderMap::new();
        let origin = request.get(header::ORIGIN).filter(|o| !o.is_empty());
        let Some(origin) = origin.filter(|o| self.origins.allow(Some(o), ""))
        else {
            return Some((StatusCode::FORBIDDEN, headers));
        };
        self.allow(&mut headers, origin);
        headers
            .insert(header::ACCESS_CONTROL_ALLOW_METHODS, self.methods.clone());
        let asked = request.get(header::ACCESS_CONTROL_REQUEST_HEADERS);
        if let Some(allowed) = self.headers.as_ref().or(asked) {
            headers
                .insert(header::ACCESS_CONTROL_ALLOW_HEADERS, allowed.clone());
        }
        if let Some(age) = &self.max_age {
            headers.insert(header::ACCESS_CONTROL_MAX_AGE, age.clone());
        }
        Some((StatusCode::NO_CONTENT, headers))
    }

    /// Sets the headers of an answer. Applying it twice changes nothing.
    pub fn apply(&self, headers: &mut HeaderMap, origin: Option<&HeaderValue>) {
        for name in ANSWERS {
            headers.remove(name);
        }
        add_vary_origin(headers);
        let Some(origin) = origin.filter(|o| !o.is_empty()) else {
            return;
        };
        if self.origins.allow(Some(origin), "") {
            self.allow(headers, origin);
            if let Some(expose) = &self.expose {
                headers.insert(
                    header::ACCESS_CONTROL_EXPOSE_HEADERS,
                    expose.clone(),
                );
            }
        }
    }

    fn allow(&self, headers: &mut HeaderMap, origin: &HeaderValue) {
        let everyone = self.origins.all && !self.credentials;
        headers.insert(
            header::ACCESS_CONTROL_ALLOW_ORIGIN,
            match everyone {
                true => HeaderValue::from_static("*"),
                false => origin.clone(),
            },
        );
        if self.credentials {
            headers.insert(
                header::ACCESS_CONTROL_ALLOW_CREDENTIALS,
                HeaderValue::from_static("true"),
            );
        }
        if !everyone {
            add_vary_origin(headers);
        }
    }
}

/// The fields that the `Vary` headers name, in lower case.
pub fn vary_fields(headers: &HeaderMap) -> impl Iterator<Item = String> + '_ {
    headers
        .get_all(header::VARY)
        .iter()
        .flat_map(|v| v.to_str().unwrap_or("*").split(','))
        .map(|f| f.trim().to_lowercase())
        .filter(|f| !f.is_empty())
}

pub fn add_vary_origin(headers: &mut HeaderMap) {
    if !vary_fields(headers).any(|f| f == "origin") {
        headers.append(header::VARY, HeaderValue::from_static("Origin"));
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn policy(origins: &[&str], credentials: bool) -> CorsPolicy {
        CorsPolicy::new(&Cors {
            enable: true,
            allowed_origins: origins.iter().map(|o| o.to_string()).collect(),
            credentials,
            max_age: Duration::from_millis(1500),
            ..Cors::default()
        })
        .unwrap()
        .unwrap()
    }

    #[test]
    fn origins_match_globs_and_the_own_host() {
        let origins =
            Origins::new(&["https://*.sai.fun".into(), "http://A.b".into()])
                .unwrap();
        let allow = |origin: &str| {
            let origin = HeaderValue::from_str(origin).unwrap();
            origins.allow(Some(&origin), "rpc.local:1")
        };
        assert!(allow("https://app.sai.fun") && allow("http://a.B"));
        assert!(allow("http://rpc.local:1"));
        assert!(!allow("https://x.app.sai.fun") && !allow("null"));
        assert!(origins.allow(None, ""));
    }

    #[test]
    fn answers_replace_those_of_the_upstream() {
        let mut headers = HeaderMap::new();
        headers.insert("access-control-allow-origin", "x".parse().unwrap());
        headers.insert("vary", "Accept-Encoding, origin".parse().unwrap());
        let origin = HeaderValue::from_static("http://a");
        policy(&["http://a"], true).apply(&mut headers, Some(&origin));
        assert_eq!(headers["access-control-allow-origin"], "http://a");
        assert_eq!(headers["access-control-allow-credentials"], "true");
        assert_eq!(headers.get_all("vary").iter().count(), 1);
        policy(&["*"], false).apply(&mut headers, Some(&origin));
        assert_eq!(headers["access-control-allow-origin"], "*");
        policy(&["http://b"], false).apply(&mut headers, Some(&origin));
        assert!(!headers.contains_key("access-control-allow-origin"));
    }

    #[test]
    fn preflight() {
        let mut request = HeaderMap::new();
        request.insert("origin", "http://a".parse().unwrap());
        let policy = policy(&["http://a"], false);
        assert!(policy.preflight(&Method::OPTIONS, &request).is_none());
        request.insert("access-control-request-method", "PUT".parse().unwrap());
        let (status, headers) =
            policy.preflight(&Method::OPTIONS, &request).unwrap();
        assert_eq!(status, 204);
        assert_eq!(headers["access-control-max-age"], "2");
        request.insert("origin", "http://b".parse().unwrap());
        let (status, _) = policy.preflight(&Method::OPTIONS, &request).unwrap();
        assert_eq!(status, 403);
    }
}
