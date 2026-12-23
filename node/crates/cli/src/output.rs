//! Text in the forms that Go's `encoding/json` and `sigs.k8s.io/yaml` give it.

use serde::Serialize;
use serde_json::{Number, Value};

/// JSON as Go writes it, which also escapes `<`, `>`, `&` and two separators.
/// Outside strings, JSON has none of these characters.
pub fn go_json(value: &(impl Serialize + ?Sized)) -> String {
    let json = serde_json::to_string(value).expect("plain data");
    escape_html(&json)
}

/// A JSON object of fields whose values are JSON already. Keeps their order,
/// and the text of a contract message, which `serde_json::Value` would not.
pub fn object(fields: &[(&str, String)]) -> String {
    let fields: Vec<_> = fields.iter().map(|(k, v)| format!("{}:{v}", go_json(k))).collect();
    format!("{{{}}}", fields.join(","))
}

/// Go's `json.MarshalIndent` with this indent.
pub fn go_json_indent(value: &(impl Serialize + ?Sized), indent: &str) -> String {
    indented(&go_json(value), indent)
}

/// The same for valid JSON text, with two spaces.
pub fn indent(json: &str) -> String {
    indented(&escape_html(json), "  ")
}

fn indented(json: &str, indent: &str) -> String {
    let mut out = String::with_capacity(json.len() * 2);
    let mut depth = 0;
    let (mut in_string, mut escaped, mut just_opened) = (false, false, false);
    for c in json.chars() {
        if in_string {
            out.push(c);
            in_string = escaped || c != '"';
            escaped = !escaped && c == '\\';
            continue;
        }
        if c.is_ascii_whitespace() {
            continue;
        }
        if matches!(c, '}' | ']') {
            depth -= 1;
            if !just_opened {
                out.push('\n');
                out.push_str(&indent.repeat(depth));
            }
        } else if just_opened {
            out.push('\n');
            out.push_str(&indent.repeat(depth));
        }
        just_opened = matches!(c, '{' | '[');
        depth += usize::from(just_opened);
        in_string = c == '"';
        out.push(c);
        match c {
            ':' => out.push(' '),
            ',' => {
                out.push('\n');
                out.push_str(&indent.repeat(depth));
            }
            _ => {}
        }
    }
    out
}

fn escape_html(json: &str) -> String {
    let mut out = String::with_capacity(json.len());
    for c in json.chars() {
        match c {
            '<' | '>' | '&' | '\u{2028}' | '\u{2029}' => {
                out.push_str(&format!("\\u{:04x}", c as u32));
            }
            c => out.push(c),
        }
    }
    out
}

/// `JSONToYAML`: block style with sorted keys and lines folded after column 80.
pub fn json_to_yaml(json: &str) -> serde_json::Result<String> {
    let mut yaml = Yaml::default();
    // Go reads the JSON as YAML, in which this character is a line break, and a
    // line break inside quotes is a space.
    match serde_json::from_str(&json.replace('\u{85}', " "))? {
        value @ (Value::Object(_) | Value::Array(_)) => yaml.node(&value, 0, true),
        value => yaml.scalar(&value, 2, true),
    }
    yaml.newline(0);
    Ok(yaml.out)
}

const WIDTH: usize = 80;

#[derive(Default)]
struct Yaml {
    out: String,
    column: usize,
}

impl Yaml {
    fn put(&mut self, text: &str) {
        self.out.push_str(text);
        self.column += text.chars().count();
    }

    fn newline(&mut self, indent: usize) {
        if !self.out.is_empty() && !self.out.ends_with('\n') {
            self.out.push('\n');
        }
        self.out.push_str(&" ".repeat(indent));
        self.column = indent;
    }

    /// Writes the entries of a list or map at `indent`. With `inline`, the first
    /// one continues the current line.
    fn node(&mut self, value: &Value, indent: usize, inline: bool) {
        match value {
            Value::Object(map) if !map.is_empty() => {
                let mut entries: Vec<_> = map.iter().collect();
                entries.sort_by(|a, b| compare_keys(a.0, b.0));
                for (i, (key, value)) in entries.into_iter().enumerate() {
                    if i > 0 || !inline {
                        self.newline(indent);
                    }
                    // shortcut: a key above 128 bytes is written like any other,
                    // use Go's `? key` form if one ever shows up.
                    self.text(key, indent, false);
                    self.put(":");
                    match value {
                        Value::Object(m) if !m.is_empty() => self.node(value, indent + 2, false),
                        Value::Array(a) if !a.is_empty() => self.node(value, indent, false),
                        _ => {
                            self.put(" ");
                            self.scalar(value, indent + 2, true);
                        }
                    }
                }
            }
            Value::Array(items) if !items.is_empty() => {
                for (i, item) in items.iter().enumerate() {
                    if i > 0 || !inline {
                        self.newline(indent);
                    }
                    self.put("- ");
                    self.node(item, indent + 2, true);
                }
            }
            scalar => self.scalar(scalar, indent, true),
        }
    }

    fn scalar(&mut self, value: &Value, indent: usize, fold: bool) {
        match value {
            Value::Null => self.put("null"),
            Value::Bool(b) => self.put(&b.to_string()),
            Value::Number(n) => self.put(&number(n)),
            Value::String(s) => self.text(s, indent, fold),
            Value::Array(_) => self.put("[]"),
            Value::Object(_) => self.put("{}"),
        }
    }

    /// `fold` is false for keys, which stay on one line.
    fn text(&mut self, s: &str, indent: usize, fold: bool) {
        let shape = Shape::of(s);
        if fold && s.contains('\n') && shape.block {
            return self.literal(s, indent);
        }
        if s.contains('\n') || !is_string(s) {
            return self.double_quoted(s, indent, fold);
        }
        let quote = !shape.plain;
        if quote && !shape.single_quoted {
            return self.double_quoted(s, indent, fold);
        }
        if quote {
            self.put("'");
        }
        let chars: Vec<char> = s.chars().collect();
        for (i, &c) in chars.iter().enumerate() {
            let single = c == ' '
                && i > 0
                && chars[i - 1] != ' '
                && chars.get(i + 1).is_some_and(|&next| next != ' ');
            if fold && single && self.column > WIDTH {
                self.newline(indent);
            } else if c == '\'' && quote {
                self.put("''");
            } else {
                self.put(c.encode_utf8(&mut [0; 4]));
                if is_other_break(c) && chars.get(i + 1).is_some_and(|c| !is_other_break(*c)) {
                    self.out.push_str(&" ".repeat(indent));
                    self.column = indent;
                }
            }
        }
        if quote {
            self.put("'");
        }
    }

    fn double_quoted(&mut self, s: &str, indent: usize, fold: bool) {
        self.put("\"");
        let chars: Vec<char> = s.chars().collect();
        let mut spaces = false;
        for (i, &c) in chars.iter().enumerate() {
            let inside = i > 0 && i + 1 < chars.len();
            if c == ' ' && fold && !spaces && inside && self.column > WIDTH {
                self.newline(indent);
                if chars[i + 1] == ' ' {
                    self.put("\\");
                }
            } else {
                let short = match c {
                    '\0' => "\\0",
                    '\u{7}' => "\\a",
                    '\u{8}' => "\\b",
                    '\t' => "\\t",
                    '\n' => "\\n",
                    '\u{b}' => "\\v",
                    '\u{c}' => "\\f",
                    '\r' => "\\r",
                    '\u{1b}' => "\\e",
                    '"' => "\\\"",
                    '\\' => "\\\\",
                    '\u{85}' => "\\N",
                    '\u{2028}' => "\\L",
                    '\u{2029}' => "\\P",
                    _ => "",
                };
                match c as u32 {
                    _ if !short.is_empty() => self.put(short),
                    _ if is_printable(c) => self.put(c.encode_utf8(&mut [0; 4])),
                    n @ ..=0xff => self.put(&format!("\\x{n:02X}")),
                    n @ ..=0xffff => self.put(&format!("\\u{n:04X}")),
                    n => self.put(&format!("\\U{n:08X}")),
                }
            }
            spaces = c == ' ';
        }
        self.put("\"");
    }

    fn literal(&mut self, s: &str, indent: usize) {
        self.put("|");
        if s.starts_with([' ', '\n']) {
            self.put("2");
        }
        if !s.ends_with('\n') {
            self.put("-");
        } else if s == "\n" || s.ends_with("\n\n") {
            self.put("+");
        }
        self.out.push('\n');
        for line in s.split_inclusive('\n') {
            if line != "\n" {
                self.out.push_str(&" ".repeat(indent));
            }
            self.out.push_str(line);
        }
        self.column = indent + s.rsplit('\n').next().map_or(0, |l| l.chars().count());
    }
}

/// Which styles can hold a string, from `yaml_emitter_analyze_scalar`.
struct Shape {
    plain: bool,
    single_quoted: bool,
    block: bool,
}

impl Shape {
    fn of(s: &str) -> Self {
        let chars: Vec<char> = s.chars().collect();
        let blank = |i: usize| chars.get(i).is_none_or(|c| matches!(c, ' ' | '\t' | '\n' | '\r'));
        let indicator = s.starts_with("---")
            || s.starts_with("...")
            || chars.iter().enumerate().any(|(i, c)| match c {
                '#' | ',' | '[' | ']' | '{' | '}' | '&' | '*' | '!' | '|' | '>' | '\'' | '"'
                | '%' | '@' | '`'
                    if i == 0 =>
                {
                    true
                }
                '?' | '-' if i == 0 => blank(1),
                ':' => blank(i + 1),
                '#' => blank(i - 1),
                _ => false,
            });
        let has_break = chars.iter().any(|c| is_other_break(*c));
        let bad = |c: char| !is_printable(c) && c != '\n' && !is_other_break(c);
        let special = chars.iter().any(|c| bad(*c)) || s.contains(" \n");
        let ends = |c: char| s.starts_with(c) || s.ends_with(c);
        Self {
            plain: !(indicator || special || ends(' ') || has_break || s.contains('\n')),
            single_quoted: !(special || s.contains("\n ")),
            block: !(special || s.ends_with(' ') || s.is_empty()),
        }
    }
}

/// Characters besides the newline that end a line in YAML 1.1.
fn is_other_break(c: char) -> bool {
    matches!(c, '\u{85}' | '\u{2028}' | '\u{2029}')
}

fn is_printable(c: char) -> bool {
    matches!(c, ' '..='~' | '\u{a0}'..='\u{d7ff}' | '\u{e000}'..='\u{fffd}')
        && !matches!(c, '\u{feff}' | '\u{2028}' | '\u{2029}')
}

/// Whether YAML reads the unquoted text back as a string.
fn is_string(s: &str) -> bool {
    const WORDS: &[&str] = &[
        "y", "Y", "yes", "Yes", "YES", "true", "True", "TRUE", "on", "On", "ON", "n", "N", "no",
        "No", "NO", "false", "False", "FALSE", "off", "Off", "OFF", "", "~", "null", "Null",
        "NULL", ".nan", ".NaN", ".NAN", ".inf", ".Inf", ".INF", "+.inf", "+.Inf", "+.INF",
        "-.inf", "-.Inf", "-.INF",
    ];
    if WORDS.contains(&s) {
        return false;
    }
    if !s.starts_with(|c: char| c.is_ascii_digit() || "+-.".contains(c)) {
        return true;
    }
    let digits = s.replace('_', "");
    !(is_integer(&digits) || is_float(&digits) || is_base_60(s) || is_timestamp(s))
}

/// Integers with a base prefix. `is_float` covers the decimal ones.
fn is_integer(s: &str) -> bool {
    let s = s.strip_prefix(['+', '-']).unwrap_or(s).to_ascii_lowercase();
    [("0x", 16), ("0o", 8), ("0b", 2)].iter().any(|(prefix, base)| {
        s.strip_prefix(prefix).is_some_and(|digits| {
            !digits.starts_with('+') && u64::from_str_radix(digits, *base).is_ok()
        })
    })
}

/// `[-+]?(\.[0-9]+|[0-9]+(\.[0-9]*)?)([eE][-+]?[0-9]+)?`, if it is in range.
fn is_float(s: &str) -> bool {
    let all_digits = |s: &str| s.bytes().all(|b| b.is_ascii_digit());
    let unsigned = s.strip_prefix(['+', '-']).unwrap_or(s);
    let (base, exponent) = match unsigned.split_once(['e', 'E']) {
        Some((base, e)) => (base, Some(e.strip_prefix(['+', '-']).unwrap_or(e))),
        None => (unsigned, None),
    };
    let (whole, fraction) = base.split_once('.').unwrap_or((base, ""));
    all_digits(whole)
        && all_digits(fraction)
        && !(whole.is_empty() && fraction.is_empty())
        && exponent.is_none_or(|e| !e.is_empty() && all_digits(e))
        && s.parse::<f64>().is_ok_and(f64::is_finite)
}

/// `[-+]?[0-9][0-9_]*(:[0-5]?[0-9])+(\.[0-9_]*)?`, such as `12:30:45`.
fn is_base_60(s: &str) -> bool {
    let s = s.strip_prefix(['+', '-']).unwrap_or(s);
    let (whole, fraction) = s.split_once('.').unwrap_or((s, ""));
    let digits = |s: &str| s.bytes().all(|b| b.is_ascii_digit() || b == b'_');
    let mut parts = whole.split(':');
    let first = parts.next().unwrap_or_default();
    let rest: Vec<_> = parts.collect();
    first.starts_with(|c: char| c.is_ascii_digit())
        && digits(first)
        && digits(fraction)
        && !rest.is_empty()
        && rest.iter().all(|p| {
            !p.is_empty() && p.len() <= 2 && p.parse::<u8>().is_ok_and(|n| n < 60) && digits(p)
        })
}

/// A date, alone or with a time after `T`, `t` or a space.
fn is_timestamp(s: &str) -> bool {
    let number = |s: &str, max: usize, range: std::ops::RangeInclusive<u32>| {
        (1..=max).contains(&s.len())
            && s.bytes().all(|b| b.is_ascii_digit())
            && s.parse().is_ok_and(|n| range.contains(&n))
    };
    let (date, time) = match s.find(['T', 't', ' ']) {
        Some(at) => (&s[..at], Some((&s[at..=at], &s[at + 1..]))),
        None => (s, None),
    };
    let date: Vec<_> = date.split('-').collect();
    let [year, month, day] = date[..] else { return false };
    if !(year.len() == 4 && number(year, 4, 0..=9999) && number(month, 2, 1..=12)) {
        return false;
    }
    let (y, m): (u32, u32) = (year.parse().unwrap_or(0), month.parse().unwrap_or(0));
    let days = match m {
        2 if y % 4 == 0 && (y % 100 != 0 || y % 400 == 0) => 29,
        2 => 28,
        4 | 6 | 9 | 11 => 30,
        _ => 31,
    };
    if !number(day, 2, 1..=days) {
        return false;
    }
    let Some((separator, time)) = time else { return true };
    let clock = if separator == " " {
        time
    } else if let Some(clock) = time.strip_suffix('Z') {
        clock
    } else {
        // An offset such as +07:00.
        let Some((clock, offset)) = time.rsplit_once(['+', '-']) else { return false };
        let zone = offset.split_once(':').is_some_and(|(h, m)| {
            h.len() == 2 && m.len() == 2 && number(h, 2, 0..=24) && number(m, 2, 0..=60)
        });
        if !zone {
            return false;
        }
        clock
    };
    let (clock, fraction) = clock.split_once('.').unwrap_or((clock, "0"));
    let parts: Vec<_> = clock.split(':').collect();
    let [h, m, sec] = parts[..] else { return false };
    number(h, 2, 0..=23)
        && number(m, 2, 0..=59)
        && number(sec, 2, 0..=59)
        && !fraction.is_empty()
        && fraction.bytes().all(|b| b.is_ascii_digit())
}

/// Integers as they are, and other numbers as `strconv.FormatFloat(f, 'g', -1)`.
fn number(n: &Number) -> String {
    if n.is_i64() || n.is_u64() {
        return n.to_string();
    }
    let text = format!("{:e}", n.as_f64().unwrap_or_default());
    let (digits, exponent) = text.split_once('e').unwrap_or((&text, "0"));
    let exponent: i32 = exponent.parse().unwrap_or_default();
    if (-4..21).contains(&exponent) && (exponent < 6 || digits.len() as i32 > 22) {
        return n.as_f64().unwrap_or_default().to_string();
    }
    let sign = if exponent < 0 { '-' } else { '+' };
    format!("{digits}e{sign}{:02}", exponent.abs())
}

/// Go orders keys for people: letters after everything else, and digits by
/// their value.
fn compare_keys(a: &str, b: &str) -> std::cmp::Ordering {
    let (a, b): (Vec<char>, Vec<char>) = (a.chars().collect(), b.chars().collect());
    let Some(i) = a.iter().zip(&b).position(|(x, y)| x != y) else {
        return a.len().cmp(&b.len());
    };
    let after_digit = i > 0 && a[i - 1].is_ascii_digit();
    match (a[i].is_alphabetic(), b[i].is_alphabetic()) {
        (true, true) => a[i].cmp(&b[i]),
        // After a digit, letters come first instead: a1b, a2, a10.
        (true, false) if after_digit => std::cmp::Ordering::Less,
        (false, true) if after_digit => std::cmp::Ordering::Greater,
        (true, false) => std::cmp::Ordering::Greater,
        (false, true) => std::cmp::Ordering::Less,
        (false, false) => {
            let run = |s: &[char]| -> String {
                s[i..].iter().take_while(|c| c.is_ascii_digit()).collect()
            };
            let (x, y) = (run(&a), run(&b));
            // After a nonzero digit, a zero starts the rest of a number, so the
            // longer run is larger.
            let in_number = (a[i] == '0' || b[i] == '0')
                && a[..i].iter().rev().take_while(|c| c.is_ascii_digit()).any(|c| *c != '0');
            let value = |s: &str| -> u128 {
                let text = if in_number { format!("1{s}") } else { format!("0{s}") };
                text.parse().unwrap_or(u128::MAX)
            };
            value(&x).cmp(&value(&y)).then(x.len().cmp(&y.len())).then(a[i].cmp(&b[i]))
        }
    }
}

#[cfg(test)]
#[path = "output_test.rs"]
mod tests;
