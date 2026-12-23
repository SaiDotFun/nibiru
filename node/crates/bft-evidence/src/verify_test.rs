use nibiru_bft::EvidencePool;

use crate::testutil::{chain, decode, vectors};

/// Every piece of evidence gets the answer that Go gives, from a peer as well
/// as in a block.
#[test]
fn answers_as_go_does() {
    let chain = chain();
    let vectors = vectors(&chain);
    let mut wrong = Vec::new();
    for (i, vector) in vectors.iter().enumerate() {
        let mut state = chain.state.clone();
        state.consensus_params.evidence = vector.limits;
        let answers = ["add", "check"].map(|how| {
            let pool = chain.pool(&format!("{how}{i}"));
            pool.update(&state, &[]);
            let ev = decode(&vector.bytes).map_err(|e| e.to_string())?;
            match how {
                "add" => pool.add(ev).map_err(|e| e.to_string()),
                _ => pool.check(&[ev]).map_err(|e| e.to_string()),
            }
        });
        if answers.iter().any(|a| a.is_ok() != vector.accepted) {
            wrong.push((&vector.name, vector.accepted, answers));
        }
    }
    assert!(wrong.is_empty(), "{wrong:#?}");
    let accepted = vectors.iter().filter(|v| v.accepted).count();
    assert!(accepted > 5 && vectors.len() - accepted > 5);
}
