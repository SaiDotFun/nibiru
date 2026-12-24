//! What the headers of an upstream say about giving its answer to others.

use std::time::Duration;

use hyper::header::{self, HeaderMap, HeaderName, HeaderValue};

use crate::cors::vary_fields;
use crate::upstream::is_connection_header;

fn directives(headers: &HeaderMap) -> Vec<String> {
    headers
        .get_all(header::CACHE_CONTROL)
        .iter()
        .flat_map(|v| v.to_str().unwrap_or("no-store").split(','))
        .map(|d| d.trim().to_lowercase())
        .collect()
}

/// Whether the answer may be stored. `origin`: the request had one.
/// `encodings`: the key of the cache has the encodings that the client takes.
pub fn storable(headers: &HeaderMap, origin: bool, encodings: bool) -> bool {
    let directives = directives(headers);
    let forbidden =
        |d: &String| matches!(d.as_str(), "no-store" | "no-cache" | "private");
    let mut max_age = None;
    let mut shared_max_age = None;
    for directive in &directives {
        if let Some(age) = directive.strip_prefix("s-maxage=") {
            shared_max_age = Some(age.trim());
        } else if let Some(age) = directive.strip_prefix("max-age=") {
            max_age = Some(age.trim());
        }
    }
    !directives.iter().any(forbidden)
        && shared_max_age.or(max_age) != Some("0")
        && vary_fields(headers).all(|field| match field.as_str() {
            "accept-encoding" => encodings,
            "origin" => same_for_all_origins(headers, origin),
            _ => false,
        })
}

fn same_for_all_origins(headers: &HeaderMap, origin: bool) -> bool {
    match origin {
        true => allows_everyone(headers),
        false => !headers.contains_key(header::ACCESS_CONTROL_ALLOW_ORIGIN),
    }
}

pub fn allows_everyone(headers: &HeaderMap) -> bool {
    let mut allowed =
        headers.get_all(header::ACCESS_CONTROL_ALLOW_ORIGIN).iter();
    matches!((allowed.next(), allowed.next()), (Some(v), None) if v == "*")
}

/// How long the answer may be served after its time.
pub fn stale_window(headers: &HeaderMap, configured: Duration) -> Duration {
    let strict = directives(headers)
        .iter()
        .any(|d| matches!(d.as_str(), "must-revalidate" | "proxy-revalidate"));
    if strict {
        Duration::ZERO
    } else {
        configured
    }
}

/// How old the answer was already when it came.
pub fn age(headers: &HeaderMap) -> Option<u64> {
    headers.get(header::AGE)?.to_str().ok()?.trim().parse().ok()
}

/// The headers that a stored HTTP answer keeps.
pub fn kept(headers: &HeaderMap, more: &[HeaderName]) -> HeaderMap {
    let always = [
        header::CONTENT_TYPE,
        header::CONTENT_ENCODING,
        header::CACHE_CONTROL,
        header::ETAG,
        header::VARY,
        header::LAST_MODIFIED,
        header::RETRY_AFTER,
    ];
    let more = more.iter().filter(|n| !is_connection_header(n));
    let mut kept = HeaderMap::new();
    let mut keep = |name: &HeaderName| {
        let values: Vec<_> =
            headers.get_all(name).iter().map(|v| v.as_bytes()).collect();
        if values.is_empty() {
            return;
        }
        if let Ok(all) = HeaderValue::from_bytes(&values.join(&b", "[..])) {
            kept.insert(name.clone(), all);
        }
    };
    always.iter().chain(more).for_each(&mut keep);
    if allows_everyone(headers) {
        keep(&header::ACCESS_CONTROL_ALLOW_ORIGIN);
        keep(&header::ACCESS_CONTROL_EXPOSE_HEADERS);
    }
    kept
}

/// The encodings that a client takes, the same text for the same meaning.
pub fn accepted_encodings(headers: &HeaderMap) -> String {
    let mut accepted: Vec<(String, f64)> = Vec::new();
    let mut excluded: Vec<String> = Vec::new();
    // Like Go, only the first header counts.
    let value = headers.get(header::ACCEPT_ENCODING);
    let value = value.and_then(|v| v.to_str().ok()).unwrap_or("");
    for token in value.split(',').map(str::trim).filter(|t| !t.is_empty()) {
        let mut parts = token.split(';');
        let coding = parts.next().unwrap_or("").trim().to_lowercase();
        let quality = parts
            .filter_map(|p| {
                let p = p.trim().to_lowercase();
                p.strip_prefix("q=")?.trim().parse::<f64>().ok()
            })
            .last()
            .unwrap_or(1.0);
        if quality <= 0.0 {
            accepted.retain(|(c, _)| *c != coding);
            excluded.push(coding);
        } else if !excluded.contains(&coding) {
            accepted.retain(|(c, _)| *c != coding);
            accepted.push((coding, quality));
        }
    }
    let out = |c: &str| excluded.iter().any(|e| e == c);
    if !out("identity")
        && !out("*")
        && !accepted.iter().any(|(c, _)| c == "identity")
    {
        accepted.push(("identity".into(), 1.0));
    }
    let mut tokens: Vec<String> =
        accepted.iter().map(|(c, q)| format!("{c};q={q}")).collect();
    if accepted.iter().any(|(c, _)| c == "*") {
        tokens.extend(excluded.iter().map(|c| format!("!{c}")));
    }
    tokens.sort();
    tokens.dedup();
    tokens.join(",")
}

#[cfg(test)]
mod tests {
    use super::*;

    fn map(headers: &[(&'static str, &'static str)]) -> HeaderMap {
        let mut map = HeaderMap::new();
        for (name, value) in headers {
            map.append(*name, HeaderValue::from_static(value));
        }
        map
    }

    #[test]
    fn upstreams_decide_what_is_stored() {
        let ok = |headers: &[(&'static str, &'static str)], origin| {
            storable(&map(headers), origin, true)
        };
        assert!(ok(&[], false));
        for no in ["no-store", "a, Private", "max-age=0", "s-maxage=0"] {
            assert!(!ok(&[("cache-control", no)], false), "{no}");
        }
        assert!(ok(&[("cache-control", "max-age=0, s-maxage=5")], false));
        assert!(ok(&[("vary", "Accept-Encoding")], false));
        assert!(!storable(
            &map(&[("vary", "Accept-Encoding")]),
            false,
            false
        ));
        assert!(!ok(&[("vary", "*")], false));
        assert!(!ok(&[("vary", "Cookie")], false));
        let origin = ("vary", "Origin");
        let everyone = ("access-control-allow-origin", "*");
        assert!(ok(&[origin], false) && !ok(&[origin], true));
        assert!(ok(&[origin, everyone], true));
        assert!(!ok(&[origin, everyone], false));
    }

    #[test]
    fn few_headers_are_kept() {
        let headers = map(&[
            ("content-type", "a"),
            ("vary", "Origin"),
            ("vary", "Accept-Encoding"),
            ("set-cookie", "secret"),
            ("x-height", "5"),
            ("connection", "x"),
            ("access-control-allow-origin", "http://a"),
        ]);
        let more = ["x-height", "connection"].map(HeaderName::from_static);
        let kept = kept(&headers, &more);
        assert_eq!(kept.len(), 3);
        assert_eq!(kept["vary"], "Origin, Accept-Encoding");
        assert_eq!(kept["x-height"], "5");
    }

    #[test]
    fn strict_answers_do_not_get_stale() {
        let window = Duration::from_secs(5);
        let strict = map(&[("cache-control", "max-age=5, Must-Revalidate")]);
        assert_eq!(stale_window(&strict, window), Duration::ZERO);
        assert_eq!(stale_window(&map(&[]), window), window);
    }

    #[test]
    fn encodings_are_compared_by_meaning() {
        let same = |a: &'static str, b: &'static str| {
            accepted_encodings(&map(&[("accept-encoding", a)]))
                == accepted_encodings(&map(&[("accept-encoding", b)]))
        };
        assert!(same("gzip, br", "BR;q=1.0,gzip"));
        assert!(same("", "identity"));
        assert!(!same("gzip", "gzip;q=0.5"));
        assert!(!same("gzip", "gzip, identity;q=0"));
        assert!(!same("*", "*, gzip;q=0"));
        assert!(same("br;q=0", ""));
    }
}
