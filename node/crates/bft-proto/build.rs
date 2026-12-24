//! Generates every message in `bft/proto`, so Rust and Go nodes share one
//! definition. `protox` compiles the files in Rust, so no `protoc` is needed.

use std::collections::HashMap;
use std::fmt::Write;
use std::path::{Path, PathBuf};

use prost_types::field_descriptor_proto::{Label, Type};
use prost_types::{DescriptorProto, FieldDescriptorProto, FileDescriptorSet};

type Result<T> = std::result::Result<T, Box<dyn std::error::Error>>;

fn main() -> Result<()> {
    let root = Path::new("../../../bft/proto");
    let includes = [root, Path::new("proto")];
    for dir in includes {
        println!("cargo:rerun-if-changed={}", dir.display());
    }
    let mut files = Vec::new();
    collect(&root.join("tendermint"), &mut files)?;
    files.sort();
    let mut set = protox::compile(files, includes)?;
    // Any bytes are allowed here, and they are part of the block hash.
    set.file
        .iter_mut()
        .filter(|f| f.package() == "tendermint.types")
        .flat_map(|f| &mut f.message_type)
        .filter(|m| m.name() == "Header")
        .flat_map(|m| &mut m.field)
        .find(|f| f.name() == "chain_id")
        .ok_or("no Header.chain_id")?
        .set_type(Type::Bytes);

    let out = PathBuf::from(std::env::var("OUT_DIR")?);
    std::fs::write(out.join("fields.rs"), field_tables(&set)?)?;
    prost_build::Config::new()
        .bytes(["."])
        .enable_type_names()
        .include_file("proto.rs")
        .compile_fds(set)?;
    Ok(())
}

fn collect(dir: &Path, files: &mut Vec<PathBuf>) -> std::io::Result<()> {
    for entry in std::fs::read_dir(dir)? {
        let path = entry?.path();
        if path.is_dir() {
            collect(&path, files)?;
        } else if path.extension().is_some_and(|e| e == "proto") {
            files.push(path);
        }
    }
    Ok(())
}

/// The tables for `src/decode.rs`: one per message, and a function that finds
/// them by name.
fn field_tables(set: &FileDescriptorSet) -> Result<String> {
    let messages: Vec<(String, &DescriptorProto)> = set
        .file
        .iter()
        .filter(|f| f.package().starts_with("tendermint."))
        .flat_map(|f| {
            f.message_type
                .iter()
                // Never decoded, only encoded to be signed.
                .filter(|m| !m.name().starts_with("Canonical"))
                .map(|m| (format!("{}.{}", f.package(), m.name()), m))
        })
        .collect();
    let index: HashMap<String, usize> = messages
        .iter()
        .enumerate()
        .map(|(i, (name, _))| (format!(".{name}"), i))
        .collect();

    let mut tables = String::new();
    let mut names = String::new();
    for (i, (name, message)) in messages.iter().enumerate() {
        if !message.nested_type.is_empty() {
            return Err(format!("{name} has nested messages").into());
        }
        let fields = &message.field;
        writeln!(tables, "static M{i}: [Field; {}] = [", fields.len())?;
        for field in fields {
            let kind = kind(field, &index)?;
            let last = matches!(&kind[..], "Time" | "Duration");
            let repeat = match field.oneof_index {
                Some(i) => format!("Last({})", -1 - i),
                None if field.label() == Label::Repeated => "Keep".into(),
                None if last => format!("Last({})", field.number()),
                None if kind.starts_with("Message") => "Merge".into(),
                None => "Keep".into(),
            };
            writeln!(
                tables,
                "Field {{ number: {}, kind: Kind::{kind}, \
                 repeat: Repeat::{repeat} }},",
                field.number()
            )?;
        }
        writeln!(tables, "];")?;
        writeln!(names, "{name:?} => &M{i},")?;
    }
    writeln!(names, "\"google.protobuf.BytesValue\" => BYTES_VALUE,")?;
    Ok(format!(
        "{tables}\nfn fields(name: &str) -> Option<Fields> {{\n\
         Some(match name {{\n{names}_ => return None,\n}})\n}}\n"
    ))
}

fn kind(
    field: &FieldDescriptorProto,
    index: &HashMap<String, usize>,
) -> Result<String> {
    Ok(match field.r#type() {
        Type::Int32
        | Type::Int64
        | Type::Uint32
        | Type::Uint64
        | Type::Bool
        | Type::Enum => match field.label() {
            Label::Repeated => "Packed".into(),
            _ => "Varint".into(),
        },
        Type::Bytes => "Bytes".into(),
        Type::String => "String".into(),
        Type::Message => match field.type_name() {
            ".google.protobuf.Timestamp" => "Time".into(),
            ".google.protobuf.Duration" => "Duration".into(),
            name => {
                let i = index.get(name).ok_or(format!("unknown {name}"))?;
                format!("Message(&M{i})")
            }
        },
        other => return Err(format!("{}: add {other:?}", field.name()).into()),
    })
}
