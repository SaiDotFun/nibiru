use super::*;

fn events(pairs: &[(&str, &str)]) -> Events {
    let mut events = Events::new();
    for (key, value) in pairs {
        let values = events.entry(key.to_string()).or_default();
        values.push(value.to_string());
    }
    events
}

/// Go wrote the expected lines, see `testdata/queries`.
#[test]
fn parses_and_matches_as_go_does() {
    let vectors = include_str!("../testdata/queries/vectors.jsonl");
    let mut wrong = Vec::new();
    let mut count = 0;
    for line in vectors.lines() {
        #[derive(serde::Deserialize)]
        struct Vector {
            query: String,
            canonical: String,
            error: String,
            slim: String,
            slim_error: String,
            /// For each entry of `events` in the generator.
            matches: Vec<bool>,
        }
        let v: Vector = serde_json::from_str(line).unwrap();
        count += 1;
        let query = match Query::parse(&v.query) {
            Ok(query) => query,
            Err(e) => {
                // Go adds the reason of `time.Parse` for a bad time.
                let same = match e.split_once(" value: ") {
                    Some((start, _)) => v.error.starts_with(start),
                    None => e == v.error,
                };
                if !same {
                    wrong.push(format!("{:?}: {e} / {}", v.query, v.error));
                }
                continue;
            }
        };
        if query.to_string() != v.canonical || !v.error.is_empty() {
            wrong.push(format!(
                "{:?}: {query} / {}{}",
                v.query, v.canonical, v.error
            ));
            continue;
        }
        assert!(Query::parse_canonical(&v.canonical).is_ok());
        let slim = match crate::filter::LiveFilter::from_query(&query) {
            Ok(filter) => (filter.key(), String::new()),
            Err(e) => (String::new(), e),
        };
        if slim != (v.slim.clone(), v.slim_error.clone()) {
            wrong.push(format!(
                "{:?}: {slim:?} / {} {}",
                v.query, v.slim, v.slim_error
            ));
        }
        let matches: Vec<_> =
            samples().iter().map(|e| query.matches(e)).collect();
        if matches != v.matches {
            wrong.push(format!("{:?}: {matches:?} / {:?}", v.query, v.matches));
        }
    }
    assert!(wrong.is_empty(), "{}", wrong.join("\n"));
    assert!(count > 100, "only {count} vectors");
}

/// The same as in `testdata/queries/main.go`.
fn samples() -> Vec<Events> {
    vec![
        events(&[("tm.event", "Tx"), ("tx.height", "5"), ("a.b", "x")]),
        events(&[
            ("tm.event", "NewBlock"),
            ("a.b", "10.50unibi"),
            ("a.b", "yy"),
            ("a.b.c", "100000000000000000000000000000001"),
            ("t.t", "2024-05-06T07:08:09.5+02:00"),
            ("t.d", "2024-05-06"),
        ]),
        events(&[("a.n", "-5"), ("a.b", ""), ("a.z", "007")]),
    ]
}
