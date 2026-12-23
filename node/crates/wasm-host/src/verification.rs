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
    let end = text
        .iter()
        .position(|b| !is_scheme(b))
        .unwrap_or(text.len());
    let has_scheme = text.get(end) == Some(&b':');
    if has_scheme && end == 0 {
        return false;
    }
    let has_scheme = has_scheme && text[0].is_ascii_alphabetic();
    let rest = if has_scheme { &text[end + 1..] } else { text };
    let rest = rest.split(|b| *b == b'?').next().unwrap_or_default();
    if !rest.starts_with(b"/") {
        return has_scheme;
    }
    match rest.strip_prefix(b"//").filter(|_| has_scheme) {
        Some(rest) => {
            let end = rest.iter().position(|b| *b == b'/').unwrap_or(rest.len());
            is_authority(&rest[..end]) && is_unescapable(&rest[end..])
        }
        None => is_unescapable(rest),
    }
}

/// Every `%` starts two hex digits.
fn is_unescapable(text: &[u8]) -> bool {
    text.iter()
        .enumerate()
        .filter(|(_, b)| **b == b'%')
        .all(|(i, _)| {
            let digits = text.get(i + 1..i + 3);
            digits.is_some_and(|d| d.iter().all(u8::is_ascii_hexdigit))
        })
}

fn is_authority(text: &[u8]) -> bool {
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
    if host.starts_with(b"[") {
        let Some(end) = host.iter().rposition(|b| *b == b']') else {
            return false;
        };
        let address = std::str::from_utf8(&host[1..end]).unwrap_or_default();
        return is_port(&host[end + 1..])
            && address.parse::<std::net::Ipv6Addr>().is_ok();
    }
    let port = host
        .iter()
        .rposition(|b| *b == b':')
        .map_or(&b""[..], |i| &host[i..]);
    // Only bytes above ASCII may be escaped in a host.
    let escapes_ascii = host
        .windows(2)
        .any(|pair| pair[0] == b'%' && pair[1] < b'8');
    let in_host = |b: &u8| {
        *b >= 0x80
            || b.is_ascii_alphanumeric()
            || b"-._~!$&'()*+,;=:[]<>\"%".contains(b)
    };
    is_port(port)
        && !escapes_ascii
        && is_unescapable(host)
        && host.iter().all(in_host)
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
    let official = domain.is_none() && !path.contains('/');
    let name_len = domain.map_or("docker.io".len(), str::len)
        + 1
        + path.len()
        + if official { "library/".len() } else { 0 };
    name_len <= 255
        && domain.is_none_or(is_domain)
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

    #[test]
    fn source_references_follow_go() {
        for good in [
            "https://a.b/c?d=%zz",
            "/path",
            "*",
            "x:y",
            "http://u:p@h:80/",
            "http://[::1]:1/",
        ] {
            assert!(is_request_uri(good.as_bytes()), "{good}");
        }
        for bad in [
            "",
            "a",
            "a/b",
            ":x",
            "http://h:x/",
            "/%zz",
            "http://a b/",
            "/\n",
            "1a:/x",
        ] {
            assert!(!is_request_uri(bad.as_bytes()), "{bad}");
        }
        for good in [
            "cosmwasm/optimizer:0.16.0",
            "a",
            "localhost:5000/a__b",
            "a.b/c-d:T_1",
        ] {
            assert!(is_docker_ref(good.as_bytes()), "{good}");
        }
        for bad in [
            "",
            "Upper",
            "a:",
            "a//b",
            "-a",
            "a_",
            "a___b",
            "a@sha256:1",
            "a b",
        ] {
            assert!(!is_docker_ref(bad.as_bytes()), "{bad}");
        }
    }
}
