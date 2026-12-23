//! The checks of a contract's source reference: Go's `url.ParseRequestURI` and
//! `reference.ParseDockerRef`.

/// Whether `text` is a URI with a scheme, or an absolute path.
pub(crate) fn is_request_uri(text: &[u8]) -> bool {
    if text.is_empty() || text.iter().any(|b| *b < b' ' || *b == 0x7F) {
        return false;
    }
    if text == b"*" {
        return true;
    }
    let is_scheme = |b: &u8| b.is_ascii_alphanumeric() || b"+-.".contains(b);
    let end_of_scheme = text
        .iter()
        .position(|b| !is_scheme(b))
        .unwrap_or(text.len());
    let has_scheme = text.get(end_of_scheme) == Some(&b':');
    if has_scheme && end_of_scheme == 0 {
        return false;
    }
    let has_scheme = has_scheme && text[0].is_ascii_alphabetic();
    let rest = if has_scheme {
        &text[end_of_scheme + 1..]
    } else {
        text
    };
    let rest = rest.split(|b| *b == b'?').next().unwrap_or_default();
    if !rest.starts_with(b"/") {
        return has_scheme;
    }
    match rest.strip_prefix(b"//").filter(|_| has_scheme) {
        Some(rest) => {
            let end = rest.iter().position(|b| *b == b'/').unwrap_or(rest.len());
            is_authority(&text[..end_of_scheme], &rest[..end])
                && is_unescapable(&rest[end..])
        }
        None => is_unescapable(rest),
    }
}

/// The byte that two hex digits stand for.
fn unhex(digits: &[u8]) -> Option<u8> {
    let digits = std::str::from_utf8(digits).ok()?;
    let is_hex =
        digits.len() == 2 && digits.bytes().all(|b| b.is_ascii_hexdigit());
    u8::from_str_radix(digits, 16).ok().filter(|_| is_hex)
}

/// Every `%` starts two hex digits.
fn is_unescapable(text: &[u8]) -> bool {
    text.iter()
        .enumerate()
        .filter(|(_, b)| **b == b'%')
        .all(|(i, _)| text.get(i + 1..i + 3).and_then(unhex).is_some())
}

/// Decodes a host, or an address zone. Go allows escapes in a host only for `%`
/// and for bytes above ASCII, and in a zone also for bytes a host may contain.
fn unescape_host(text: &[u8], zone: bool) -> Option<Vec<u8>> {
    let is_plain = |b: u8| {
        b >= 0x80
            || b.is_ascii_alphanumeric()
            || b"-._~!$&'()*+,;=:[]<>\"".contains(&b)
    };
    let mut out = vec![];
    let mut i = 0;
    while i < text.len() {
        let mut byte = text[i];
        if byte == b'%' {
            byte = unhex(text.get(i + 1..i + 3)?)?;
            let allowed = byte == b'%'
                || byte >= 0x80
                || zone && (byte == b' ' || is_plain(byte));
            if !allowed {
                return None;
            }
            i += 3;
        } else {
            if !is_plain(byte) {
                return None;
            }
            i += 1;
        }
        out.push(byte);
    }
    Some(out)
}

fn is_authority(scheme: &[u8], text: &[u8]) -> bool {
    let (user, host) = match text.iter().rposition(|b| *b == b'@') {
        Some(at) => (&text[..at], &text[at + 1..]),
        None => (&b""[..], text),
    };
    let in_user =
        |b: &u8| b.is_ascii_alphanumeric() || b"-._:~!$&'()*+,;=%@".contains(b);
    if !user.iter().all(in_user) || !is_unescapable(user) {
        return false;
    }
    let is_port = |port: &[u8]| {
        port.is_empty()
            || port[0] == b':' && port[1..].iter().all(u8::is_ascii_digit)
    };
    match host.iter().rposition(|b| *b == b'[') {
        Some(0) => {
            let Some(end) = host.iter().rposition(|b| *b == b']') else {
                return false;
            };
            is_port(&host[end + 1..]) && is_ipv6(&host[1..end])
        }
        Some(_) => false,
        None => {
            // A web address has one colon, and other hosts may have more.
            let is_web = [&b"http"[..], b"https"]
                .iter()
                .any(|web| scheme.eq_ignore_ascii_case(web));
            let is_colon = |b: &u8| *b == b':';
            let colon = if is_web {
                host.iter().position(is_colon)
            } else {
                host.iter().rposition(is_colon)
            };
            colon.is_none_or(|i| is_port(&host[i..]))
                && unescape_host(host, false).is_some()
        }
    }
}

/// An IPv6 address, which may have a zone after `%25`.
fn is_ipv6(text: &[u8]) -> bool {
    let zone = text
        .windows(3)
        .position(|w| w == b"%25")
        .unwrap_or(text.len());
    let address = unescape_host(&text[..zone], false);
    let zone = unescape_host(&text[zone..], true);
    let (Some(address), Some(zone)) = (address, zone) else {
        return false;
    };
    let whole = [address, zone].concat();
    let address = match whole.iter().position(|b| *b == b'%') {
        Some(i) if i + 1 == whole.len() => return false,
        Some(i) => &whole[..i],
        None => &whole[..],
    };
    let address = std::str::from_utf8(address).unwrap_or_default();
    address.parse::<std::net::Ipv6Addr>().is_ok()
}

/// Whether `text` names a Docker image: `[domain/]path[:tag][@digest]`.
pub(crate) fn is_docker_ref(text: &[u8]) -> bool {
    let Ok(text) = std::str::from_utf8(text) else {
        return false;
    };
    let is_lower_hex = |s: &str| {
        s.bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
    };
    if text.len() == 64 && is_lower_hex(text) {
        return false; // an image ID, not a name
    }
    let (rest, digest) = match text.split_once('@') {
        Some((rest, digest)) => (rest, Some(digest)),
        None => (text, None),
    };
    let is_digest = |digest: &str| {
        let sizes = [("sha256:", 64), ("sha384:", 96), ("sha512:", 128)];
        sizes.iter().any(|(name, size)| {
            digest
                .strip_prefix(name)
                .is_some_and(|hex| hex.len() == *size && is_lower_hex(hex))
        })
    };
    if !digest.is_none_or(is_digest) {
        return false;
    }
    // The first part is a domain if it looks like one.
    let (domain, path) = match rest.split_once('/') {
        Some((first, path))
            if first.contains(['.', ':'])
                || first == "localhost"
                || first.to_lowercase() != first =>
        {
            (Some(first), path)
        }
        _ => (None, rest),
    };
    let (path, tag) = match path.split_once(':') {
        Some((path, tag)) => (path, Some(tag)),
        None => (path, None),
    };
    let is_tag = |tag: &str| {
        let word = |b: u8| b.is_ascii_alphanumeric() || b == b'_';
        (1..=128).contains(&tag.len())
            && word(tag.as_bytes()[0])
            && tag.bytes().all(|b| word(b) || b == b'.' || b == b'-')
    };
    // Go files a name without a domain and a slash under `library/`, and reads a
    // first part that is no domain as part of the path.
    let default =
        [None, Some("docker.io"), Some("index.docker.io")].contains(&domain);
    let prefix = match domain {
        Some(first) if !is_domain(first) => {
            if !is_path_part(first) {
                return false;
            }
            first.len() + 1
        }
        _ if default && !path.contains('/') => "library/".len(),
        _ => 0,
    };
    prefix + path.len() <= 255
        && path.split('/').all(is_path_part)
        && tag.is_none_or(is_tag)
}

fn is_domain(text: &str) -> bool {
    let (host, port) = match text.rsplit_once(':') {
        Some((host, port)) if !host.is_empty() && !port.contains(']') => {
            (host, Some(port))
        }
        _ => (text, None),
    };
    if !port
        .is_none_or(|p| !p.is_empty() && p.bytes().all(|b| b.is_ascii_digit()))
    {
        return false;
    }
    if let Some(address) =
        host.strip_prefix('[').and_then(|h| h.strip_suffix(']'))
    {
        return !address.is_empty()
            && address.bytes().all(|b| b.is_ascii_hexdigit() || b == b':');
    }
    host.split('.').all(|part| {
        !part.is_empty()
            && !part.starts_with('-')
            && !part.ends_with('-')
            && part.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
    })
}

/// Lowercase words joined by `.`, `_`, `__` or any number of `-`.
fn is_path_part(text: &str) -> bool {
    let is_word = |b: u8| b.is_ascii_digit() || b.is_ascii_lowercase();
    let bytes = text.as_bytes();
    let ends = bytes.first().zip(bytes.last());
    if !ends.is_some_and(|(first, last)| is_word(*first) && is_word(*last)) {
        return false;
    }
    text.split(|c: char| is_word(c.try_into().unwrap_or(0)))
        .all(|joint| {
            ["", ".", "_", "__"].contains(&joint)
                || joint.bytes().all(|b| b == b'-')
        })
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Each line is a kind (0 for a URI, 1 for an image), Go's answer and the
    /// text in hex: random joins of the parts that matter to Go's parsers.
    #[test]
    fn source_references_follow_go() {
        // WASM_REFERENCES names a larger recording.
        let recorded = std::env::var("WASM_REFERENCES").map_or_else(
            |_| include_str!("../testdata/references.txt").to_string(),
            |path| std::fs::read_to_string(path).unwrap(),
        );
        for line in recorded.lines() {
            let mut words = line.split(' ');
            let kind = words.next().unwrap();
            let want = words.next().unwrap() == "true";
            let text = hex::decode(words.next().unwrap()).unwrap();
            let got = match kind {
                "0" => is_request_uri(&text),
                _ => is_docker_ref(&text),
            };
            assert_eq!(got, want, "{kind} {}", text.escape_ascii());
        }
        let image = |len: usize| is_docker_ref("a".repeat(len).as_bytes());
        assert!(image(247) && !image(248));
    }
}
