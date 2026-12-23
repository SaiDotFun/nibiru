//! Decodes and encodes the ABCI messages on stdin again, for `client_test.go`.
//! Each line is `request HEX` or `response HEX`, and the answer is `HEX`.

use nibiru_node_abci::abci::{Request, Response};
use prost::Message;
use std::io::{self, BufRead, Write};

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let mut out = io::BufWriter::new(io::stdout().lock());
    for line in io::stdin().lock().lines() {
        let line = line?;
        let (kind, text) = line.split_once(' ').ok_or("no message")?;
        let bytes = (0..text.len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&text[i..i + 2], 16))
            .collect::<Result<Vec<u8>, _>>()?;
        let again = match kind {
            "request" => Request::decode(&bytes[..])?.encode_to_vec(),
            "response" => Response::decode(&bytes[..])?.encode_to_vec(),
            _ => return Err(format!("unknown kind {kind}").into()),
        };
        for byte in again {
            write!(out, "{byte:02x}")?;
        }
        writeln!(out)?;
    }
    Ok(out.flush()?)
}
