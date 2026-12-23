//! Parser for the CometBFT query language. It accepts the same strings and
//! reports the same messages as `bft/libs/pubsub/query/syntax`, except for the
//! detail text of malformed DATE and TIME values.

use nibiru_search_types::{Error, Result};

use crate::value::Timestamp;

/// Longest query in bytes that the RPC accepts.
pub const MAX_QUERY_LENGTH: usize = 512;
pub(crate) const UNSUPPORTED_OR: &str = "OR is not supported in indexed queries";
const MAX_NESTING_DEPTH: usize = 8;
const MAX_CONDITIONS: usize = 32;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Op {
    Eq,
    Lt,
    Le,
    Gt,
    Ge,
    Contains,
    Exists,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Arg {
    /// EXISTS takes no argument.
    None,
    String(String),
    /// Digits with an optional fraction, as written. Never signed.
    Number(String),
    /// A DATE or TIME value.
    Time(Timestamp),
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Condition {
    /// Composite key, such as `transfer.sender` or `tx.height`.
    pub tag: String,
    pub op: Op,
    pub arg: Arg,
}

/// Parses a query into the conditions that must all hold. OR parses but is
/// rejected, because indexed queries do not support it.
pub fn parse(query: &str) -> Result<Vec<Condition>> {
    if query.len() > MAX_QUERY_LENGTH {
        return Err(Error::Query("maximum query length exceeded".into()));
    }
    let mut p = Parser {
        scanner: Scanner::new(query),
        conditions: Vec::new(),
        saw_or: false,
    };
    p.parse_or(0).map_err(Error::Query)?;
    if !p.scanner.at_end {
        let s = &p.scanner;
        return Err(Error::Query(format!(
            "offset {}: unexpected {}",
            s.pos,
            s.tok.label()
        )));
    }
    if p.saw_or {
        return Err(Error::Query(UNSUPPORTED_OR.into()));
    }
    Ok(p.conditions)
}

type Parse<T> = std::result::Result<T, String>;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Token {
    Invalid,
    Tag,
    String,
    Number,
    Time,
    Date,
    And,
    Or,
    LParen,
    RParen,
    Op(Op),
}

impl Token {
    fn label(self) -> &'static str {
        match self {
            Token::Invalid => "invalid token",
            Token::Tag => "tag",
            Token::String => "string",
            Token::Number => "number",
            Token::Time => "timestamp",
            Token::Date => "datestamp",
            Token::And => "AND operator",
            Token::Or => "OR operator",
            Token::LParen => "(",
            Token::RParen => ")",
            Token::Op(Op::Contains) => "CONTAINS operator",
            Token::Op(Op::Exists) => "EXISTS operator",
            Token::Op(Op::Eq) => "= operator",
            Token::Op(Op::Lt) => "< operator",
            Token::Op(Op::Le) => "<= operator",
            Token::Op(Op::Gt) => "> operator",
            Token::Op(Op::Ge) => ">= operator",
        }
    }
}

struct Parser<'q> {
    scanner: Scanner<'q>,
    conditions: Vec<Condition>,
    saw_or: bool,
}

impl Parser<'_> {
    fn parse_or(&mut self, depth: usize) -> Parse<()> {
        self.parse_and(depth)?;
        while self.scanner.tok == Token::Or {
            self.saw_or = true;
            self.parse_and(depth)?;
        }
        Ok(())
    }

    fn parse_and(&mut self, depth: usize) -> Parse<()> {
        loop {
            self.scanner.next(true).map_err(|e| self.at(e))?;
            match self.scanner.tok {
                Token::LParen => {
                    if depth == MAX_NESTING_DEPTH {
                        return Err(
                            self.at("maximum query nesting depth exceeded")
                        );
                    }
                    self.parse_or(depth + 1)?;
                    if self.scanner.tok != Token::RParen {
                        return Err(self.at("expected )"));
                    }
                }
                Token::Tag => {
                    if self.conditions.len() == MAX_CONDITIONS {
                        return Err(
                            self.at("maximum query condition count exceeded")
                        );
                    }
                    let condition = self.parse_condition()?;
                    self.conditions.push(condition);
                }
                _ => return Err(self.at("expected tag or (")),
            }
            // The end of the input is valid here and leaves an invalid token.
            if let Err(e) = self.scanner.next(false) {
                if !self.scanner.at_end {
                    return Err(self.at(e));
                }
            }
            if self.scanner.tok != Token::And {
                return Ok(());
            }
        }
    }

    fn parse_condition(&mut self) -> Parse<Condition> {
        use Token::{Date, Number, String as Str, Time};
        let tag = self.scanner.text.clone();
        const OPS: [Op; 7] = [
            Op::Le,
            Op::Ge,
            Op::Lt,
            Op::Gt,
            Op::Eq,
            Op::Contains,
            Op::Exists,
        ];
        self.require(&OPS.map(Token::Op))?;
        let Token::Op(op) = self.scanner.tok else {
            unreachable!("require checked the token")
        };
        match op {
            Op::Exists => {
                return Ok(Condition {
                    tag,
                    op,
                    arg: Arg::None,
                })
            }
            Op::Contains => self.require(&[Str])?,
            Op::Eq => self.require(&[Number, Time, Date, Str])?,
            Op::Lt | Op::Le | Op::Gt | Op::Ge => {
                self.require(&[Number, Time, Date])?
            }
        }
        let text = std::mem::take(&mut self.scanner.text);
        let arg = match self.scanner.tok {
            Str => Arg::String(text),
            Number => Arg::Number(text),
            _ => Arg::Time(self.scanner.time),
        };
        Ok(Condition { tag, op, arg })
    }

    fn require(&mut self, wanted: &[Token]) -> Parse<()> {
        self.scanner.next(false).map_err(|e| self.at(e))?;
        let got = self.scanner.tok;
        if wanted.contains(&got) {
            return Ok(());
        }
        let labels: Vec<_> = wanted.iter().map(|t| t.label()).collect();
        let list = match labels.split_last() {
            Some((last, rest)) if !rest.is_empty() => {
                format!("{} or {last}", rest.join(", "))
            }
            _ => labels.concat(),
        };
        Err(self.at(format!("got {}, wanted {list}", got.label())))
    }

    fn at(&self, message: impl std::fmt::Display) -> String {
        format!("offset {}: {message}", self.scanner.pos)
    }
}

struct Scanner<'q> {
    input: &'q str,
    /// Start of the current token and end of the consumed input, in bytes.
    pos: usize,
    end: usize,
    tok: Token,
    text: String,
    time: Timestamp,
    /// The last token stopped at the end of the input.
    at_end: bool,
}

impl<'q> Scanner<'q> {
    fn new(input: &'q str) -> Self {
        let (text, time) = (String::new(), Timestamp::default());
        Scanner {
            input,
            pos: 0,
            end: 0,
            tok: Token::Invalid,
            text,
            time,
            at_end: false,
        }
    }

    fn peek(&self) -> Option<char> {
        self.input[self.end..].chars().next()
    }

    fn bump(&mut self) -> Option<char> {
        let ch = self.peek()?;
        self.end += ch.len_utf8();
        Some(ch)
    }

    fn eof(&mut self) -> String {
        self.at_end = true;
        "EOF".into()
    }

    fn invalid(&self, ch: char) -> String {
        format!("invalid input {ch} at offset {}", self.end)
    }

    fn take_while(&mut self, ok: impl Fn(char) -> bool) {
        while let Some(ch) = self.peek().filter(|&ch| ok(ch)) {
            self.text.push(ch);
            self.end += ch.len_utf8();
        }
    }

    /// Reads the next token. `want_tag` reads any run of tag characters as a
    /// tag, so keywords and numbers can name attributes.
    fn next(&mut self, want_tag: bool) -> Parse<()> {
        self.text.clear();
        self.tok = Token::Invalid;
        self.at_end = false;
        let ch = loop {
            self.pos = self.end;
            match self.bump() {
                None => return Err(self.eof()),
                Some(ch) if ch.is_whitespace() => {}
                Some(ch) => break ch,
            }
        };
        self.tok = match ch {
            '(' => Token::LParen,
            ')' => Token::RParen,
            _ if want_tag => {
                if !is_tag_char(ch) {
                    return Err(self.invalid(ch));
                }
                self.text.push(ch);
                self.take_while(is_tag_char);
                Token::Tag
            }
            '0'..='9' => {
                self.text.push(ch);
                self.take_while(|c| c.is_ascii_digit());
                if self.peek() == Some('.') {
                    self.end += 1;
                    self.text.push('.');
                    self.take_while(|c| c.is_ascii_digit());
                }
                Token::Number
            }
            '\'' => {
                self.take_while(|c| c != '\'');
                if self.bump().is_none() {
                    return Err(self.eof());
                }
                Token::String
            }
            '=' => Token::Op(Op::Eq),
            '<' | '>' => {
                let or_equal = self.peek() == Some('=');
                self.end += usize::from(or_equal);
                Token::Op(match (ch, or_equal) {
                    ('<', false) => Op::Lt,
                    ('<', true) => Op::Le,
                    (_, false) => Op::Gt,
                    (_, true) => Op::Ge,
                })
            }
            _ if ch == '_' || ch == '/' || ch.is_alphanumeric() => {
                self.text.push(ch);
                self.take_while(is_tag_char);
                self.keyword()?
            }
            _ => return Err(self.invalid(ch)),
        };
        Ok(())
    }

    fn keyword(&mut self) -> Parse<Token> {
        let spaced = self.peek() == Some(' ');
        Ok(match self.text.as_str() {
            "TIME" if spaced => {
                self.scan_time("TIME", "timestamp", |c| "-T:+Z.".contains(c))?;
                Token::Time
            }
            "DATE" if spaced => {
                self.scan_time("DATE", "datestamp", |c| c == '-')?;
                Token::Date
            }
            "AND" => Token::And,
            "OR" => Token::Or,
            "EXISTS" => Token::Op(Op::Exists),
            "CONTAINS" => Token::Op(Op::Contains),
            _ => Token::Tag,
        })
    }

    fn scan_time(
        &mut self,
        name: &str,
        label: &str,
        extra: fn(char) -> bool,
    ) -> Parse<()> {
        self.end += 1; // the space after the keyword
        self.text.clear();
        self.take_while(|c| c.is_ascii_digit() || extra(c));
        let parsed = match name {
            "DATE" => Timestamp::parse_date(&self.text),
            _ => Timestamp::parse_time(&self.text),
        };
        self.time = parsed
            .ok_or_else(|| format!("invalid {name} value: \"{}\"", self.text))?;
        // A value that parsed starts with its four-digit year.
        let year: u32 = self.text[..4].parse().unwrap_or(0);
        if !(1000..=2999).contains(&year) {
            return Err(format!("{label} year {year} out of range"));
        }
        Ok(())
    }
}

fn is_tag_char(c: char) -> bool {
    !c.is_whitespace() && !"\\()\"'=><".contains(c)
}

#[cfg(test)]
#[path = "syntax_test.rs"]
mod tests;
