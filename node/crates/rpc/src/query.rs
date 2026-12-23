//! The query language of subscriptions, as in `bft/libs/pubsub/query`.
//!
//! Unlike the language of the searches, it has `OR` and parentheses. A query
//! has a canonical form, which identifies the subscription.

use std::cmp::Ordering;
use std::collections::BTreeMap;
use std::fmt::{self, Display};

use nibiru_bft_types::Time;

use crate::json::parse_rfc3339;

const MAX_LENGTH: usize = 512;
const MAX_DEPTH: usize = 8;
const MAX_CONDITIONS: usize = 32;

/// The attribute values of a message by `type.key`.
pub type Events = BTreeMap<String, Vec<String>>;

#[derive(Clone, Debug, PartialEq)]
pub enum Query {
    /// Every condition must match, each with any event.
    All(Vec<Condition>),
    And(Vec<Query>),
    Or(Vec<Query>),
}

#[derive(Clone, Debug, PartialEq)]
pub struct Condition {
    pub tag: String,
    pub test: Test,
}

#[derive(Clone, Debug, PartialEq)]
pub enum Test {
    Exists,
    Contains(String),
    Equals(String),
    /// One of `=`, `<`, `<=`, `>` and `>=`.
    Compare(&'static str, Operand),
}

/// A number, a time or a date, with the text it was written as.
#[derive(Clone, Debug, PartialEq)]
pub enum Operand {
    Number(String),
    Time(String, Time),
    Date(String, Time),
}

impl Query {
    pub fn parse(text: &str) -> Result<Self, String> {
        match text.len() <= MAX_LENGTH {
            true => parse(text),
            false => Err(TOO_LONG.into()),
        }
    }

    /// For ending a subscription. The canonical form of an accepted query may
    /// be longer than the limit.
    pub fn parse_canonical(text: &str) -> Result<Self, String> {
        if text.len() <= MAX_LENGTH {
            return parse(text);
        }
        if text.len() <= 2 * MAX_LENGTH {
            match parse(text) {
                Ok(query) if query.to_string() == text => return Ok(query),
                _ => {}
            }
        }
        Err(TOO_LONG.into())
    }

    pub fn matches(&self, events: &Events) -> bool {
        match self {
            Self::All(conditions) => {
                conditions.iter().all(|c| c.matches(events))
            }
            Self::And(terms) => terms.iter().all(|t| t.matches(events)),
            Self::Or(terms) => terms.iter().any(|t| t.matches(events)),
        }
    }
}

const TOO_LONG: &str = "maximum query length exceeded";

fn joined(
    f: &mut fmt::Formatter,
    parts: impl Iterator<Item = String>,
    by: &str,
) -> fmt::Result {
    f.write_str(&parts.collect::<Vec<_>>().join(by))
}

impl Display for Query {
    fn fmt(&self, f: &mut fmt::Formatter) -> fmt::Result {
        match self {
            Self::All(conditions) => {
                joined(f, conditions.iter().map(|c| c.to_string()), " AND ")
            }
            Self::And(terms) => {
                let part = |term: &Query| match term {
                    Self::Or(_) => format!("({term})"),
                    _ => term.to_string(),
                };
                joined(f, terms.iter().map(part), " AND ")
            }
            Self::Or(terms) => {
                joined(f, terms.iter().map(|t| t.to_string()), " OR ")
            }
        }
    }
}

impl Display for Condition {
    fn fmt(&self, f: &mut fmt::Formatter) -> fmt::Result {
        let tag = &self.tag;
        match &self.test {
            Test::Exists => write!(f, "{tag} EXISTS"),
            Test::Contains(text) => write!(f, "{tag} CONTAINS '{text}'"),
            Test::Equals(text) => write!(f, "{tag} = '{text}'"),
            Test::Compare(op, operand) => match operand {
                Operand::Number(text) => write!(f, "{tag} {op} {text}"),
                Operand::Time(text, _) => write!(f, "{tag} {op} TIME {text}"),
                Operand::Date(text, _) => write!(f, "{tag} {op} DATE {text}"),
            },
        }
    }
}

impl Condition {
    fn matches(&self, events: &Events) -> bool {
        let values = events.get(&self.tag).into_iter().flatten();
        if values.into_iter().any(|value| self.test.accepts(value)) {
            return true;
        }
        // A tag that is only an event type has an empty value.
        self.test.accepts("")
            && events.keys().any(|key| {
                key.rsplit_once('.')
                    .is_some_and(|(kind, _)| kind == self.tag)
            })
    }
}

impl Test {
    fn accepts(&self, value: &str) -> bool {
        let (op, order) = match self {
            Self::Exists => return true,
            Self::Contains(text) => return value.contains(text),
            Self::Equals(text) => return value == text,
            Self::Compare(op, operand) => (*op, operand.compared_to(value)),
        };
        // From the side of the value.
        match order.map(Ordering::reverse) {
            None => false,
            Some(Ordering::Equal) => matches!(op, "=" | "<=" | ">="),
            Some(Ordering::Less) => matches!(op, "<" | "<="),
            Some(Ordering::Greater) => matches!(op, ">" | ">="),
        }
    }
}

impl Operand {
    fn compared_to(&self, value: &str) -> Option<Ordering> {
        match self {
            Self::Number(own) => Some(number(own)?.cmp(&number(value)?)),
            Self::Time(_, own) => Some(own.cmp(&parse_rfc3339(value)?)),
            Self::Date(_, own) => Some(own.cmp(&parse_date(value)?)),
        }
    }
}

/// The number that `text` starts with, ready to compare: the digits before the
/// point by length and then by value, and the digits after it. A unit after
/// the number is ignored, as in `100unibi`. Exact at any size.
fn number(text: &str) -> Option<(usize, &str, &str)> {
    let digits =
        |text: &str| text.bytes().take_while(|b| b.is_ascii_digit()).count();
    let (whole, rest) = text.split_at(digits(text));
    if whole.is_empty() {
        return None;
    }
    let fraction = rest.strip_prefix('.').unwrap_or_default();
    let fraction = &fraction[..digits(fraction)];
    let whole = whole.trim_start_matches('0');
    Some((whole.len(), whole, fraction.trim_end_matches('0')))
}

fn parse_date(text: &str) -> Option<Time> {
    parse_rfc3339(&format!("{text}T00:00:00Z"))
        .filter(|_| text.len() == "yyyy-mm-dd".len())
}

fn parse(text: &str) -> Result<Query, String> {
    let failed = |e: Fail| format!("failed to parse query: {e}");
    match Parser::new(text, false).parse() {
        // A plain list of conditions has no limit but the length.
        Err(Fail::TooMany(at)) => Parser::new(text, true)
            .parse()
            .map_err(|_| failed(Fail::TooMany(at))),
        other => other.map_err(failed),
    }
}

#[derive(Debug)]
enum Fail {
    /// At this offset. The scanner reports the end of the text as `EOF`.
    At(usize, String),
    TooMany(usize),
}

impl Display for Fail {
    fn fmt(&self, f: &mut fmt::Formatter) -> fmt::Result {
        match self {
            Self::At(offset, why) => write!(f, "offset {offset}: {why}"),
            Self::TooMany(offset) => write!(
                f,
                "offset {offset}: maximum query condition count exceeded"
            ),
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Token {
    Invalid,
    Tag,
    Text,
    Number,
    Time,
    Date,
    And,
    Contains,
    Exists,
    Equal,
    Less,
    LessEqual,
    Greater,
    GreaterEqual,
    Or,
    Open,
    Close,
}

impl Display for Token {
    fn fmt(&self, f: &mut fmt::Formatter) -> fmt::Result {
        f.write_str(match self {
            Self::Invalid => "invalid token",
            Self::Tag => "tag",
            Self::Text => "string",
            Self::Number => "number",
            Self::Time => "timestamp",
            Self::Date => "datestamp",
            Self::And => "AND operator",
            Self::Contains => "CONTAINS operator",
            Self::Exists => "EXISTS operator",
            Self::Equal => "= operator",
            Self::Less => "< operator",
            Self::LessEqual => "<= operator",
            Self::Greater => "> operator",
            Self::GreaterEqual => ">= operator",
            Self::Or => "OR operator",
            Self::Open => "(",
            Self::Close => ")",
        })
    }
}

struct Parser<'a> {
    rest: &'a str,
    length: usize,
    /// Where the current token starts.
    start: usize,
    token: Token,
    text: String,
    at_end: bool,
    conditions: usize,
    /// Without groups and without a limit on conditions.
    plain: bool,
}

const END: &str = "EOF";

impl<'a> Parser<'a> {
    fn new(text: &'a str, plain: bool) -> Self {
        Self {
            rest: text,
            length: text.len(),
            start: 0,
            token: Token::Invalid,
            text: String::new(),
            at_end: false,
            conditions: 0,
            plain,
        }
    }

    fn offset(&self) -> usize {
        self.length - self.rest.len()
    }

    fn at<T>(&self, why: impl Display) -> Result<T, Fail> {
        Err(Fail::At(self.start, why.to_string()))
    }

    fn parse(mut self) -> Result<Query, Fail> {
        let query = self.any_of(0)?;
        match self.at_end {
            true => Ok(query),
            false => self.at(format_args!("unexpected {}", self.token)),
        }
    }

    fn any_of(&mut self, depth: usize) -> Result<Query, Fail> {
        let first = self.all_of(depth)?;
        if self.token != Token::Or {
            return Ok(first);
        }
        if self.plain {
            return self.at("OR is not supported in indexed queries");
        }
        let mut terms = Vec::new();
        let mut next = first;
        loop {
            match next {
                Query::Or(inner) => terms.extend(inner),
                other => terms.push(other),
            }
            if self.token != Token::Or {
                return Ok(Query::Or(terms));
            }
            next = self.all_of(depth)?;
        }
    }

    fn all_of(&mut self, depth: usize) -> Result<Query, Fail> {
        let mut out = Conjunction::default();
        loop {
            if let Err(why) = self.scan(true) {
                return self.at(why);
            }
            match self.token {
                Token::Open => {
                    if self.plain || depth == MAX_DEPTH {
                        return self.at("maximum query nesting depth exceeded");
                    }
                    let inner = self.any_of(depth + 1)?;
                    if self.token != Token::Close {
                        return self.at("expected )");
                    }
                    out.add(inner);
                }
                Token::Tag => {
                    self.conditions += 1;
                    if !self.plain && self.conditions > MAX_CONDITIONS {
                        return Err(Fail::TooMany(self.start));
                    }
                    let condition = self.condition()?;
                    out.conditions.push(condition);
                }
                _ => return self.at("expected tag or ("),
            }
            match self.scan(false) {
                Err(why) if why != END => return self.at(why),
                _ => {}
            }
            if self.token != Token::And {
                return Ok(out.finish());
            }
        }
    }

    fn condition(&mut self) -> Result<Condition, Fail> {
        use Token::*;
        let tag = std::mem::take(&mut self.text);
        self.require(&[
            LessEqual,
            GreaterEqual,
            Less,
            Greater,
            Equal,
            Contains,
            Exists,
        ])?;
        let op = match self.token {
            Exists => {
                return Ok(Condition {
                    tag,
                    test: Test::Exists,
                })
            }
            Contains => {
                self.require(&[Text])?;
                let test = Test::Contains(std::mem::take(&mut self.text));
                return Ok(Condition { tag, test });
            }
            Equal => "=",
            Less => "<",
            LessEqual => "<=",
            Greater => ">",
            _ => ">=",
        };
        match op {
            "=" => self.require(&[Number, Time, Date, Text])?,
            _ => self.require(&[Number, Time, Date])?,
        }
        let text = std::mem::take(&mut self.text);
        // The scanner has checked the times.
        let test = match self.token {
            Text => Test::Equals(text),
            Number => Test::Compare(op, Operand::Number(text)),
            Time => {
                let time = parse_rfc3339(&text).unwrap_or_default();
                Test::Compare(op, Operand::Time(text, time))
            }
            _ => {
                let time = parse_date(&text).unwrap_or_default();
                Test::Compare(op, Operand::Date(text, time))
            }
        };
        Ok(Condition { tag, test })
    }

    fn require(&mut self, tokens: &[Token]) -> Result<(), Fail> {
        if let Err(why) = self.scan(false) {
            return self.at(why);
        }
        if tokens.contains(&self.token) {
            return Ok(());
        }
        let mut names: Vec<_> = tokens.iter().map(|t| t.to_string()).collect();
        let last = names.pop().unwrap_or_default();
        let wanted = match names.is_empty() {
            true => last,
            false => format!("{} or {last}", names.join(", ")),
        };
        self.at(format_args!("got {}, wanted {wanted}", self.token))
    }

    /// Reads the next token. The error is [`END`] at the end of the text.
    fn scan(&mut self, want_tag: bool) -> Result<(), String> {
        self.token = Token::Invalid;
        self.text.clear();
        self.at_end = false;
        self.start = self.offset();
        let trimmed = self.rest.trim_start();
        self.rest = trimmed;
        let Some(first) = trimmed.chars().next() else {
            self.start = self.offset();
            self.at_end = true;
            return Err(END.into());
        };
        self.start = self.offset();
        let simple = match first {
            '(' => Some(Token::Open),
            ')' => Some(Token::Close),
            _ => None,
        };
        if let Some(token) = simple {
            self.rest = &self.rest[1..];
            self.token = token;
            return Ok(());
        }
        if want_tag {
            if !is_tag_char(first) {
                return self.invalid(first);
            }
            self.text = self.take(is_tag_char).into();
            self.token = Token::Tag;
            return Ok(());
        }
        match first {
            '0'..='9' => {
                self.text = self.take(|c| c.is_ascii_digit()).into();
                if let Some(rest) = self.rest.strip_prefix('.') {
                    self.rest = rest;
                    self.text.push('.');
                    let fraction = self.take(|c| c.is_ascii_digit());
                    self.text.push_str(fraction);
                }
                self.token = Token::Number;
            }
            '\'' => {
                let Some((text, rest)) = self.rest[1..].split_once('\'') else {
                    self.rest = "";
                    self.at_end = true;
                    return Err(END.into());
                };
                (self.text, self.rest) = (text.into(), rest);
                self.token = Token::Text;
            }
            '=' => self.operator(1, Token::Equal),
            '<' if self.rest.starts_with("<=") => {
                self.operator(2, Token::LessEqual)
            }
            '<' => self.operator(1, Token::Less),
            '>' if self.rest.starts_with(">=") => {
                self.operator(2, Token::GreaterEqual)
            }
            '>' => self.operator(1, Token::Greater),
            c if c == '_' || c == '/' || c.is_alphanumeric() => {
                return self.word();
            }
            other => return self.invalid(other),
        }
        Ok(())
    }

    fn operator(&mut self, length: usize, token: Token) {
        self.rest = &self.rest[length..];
        self.token = token;
    }

    fn word(&mut self) -> Result<(), String> {
        let word = self.take(is_tag_char);
        let spaced = self.rest.starts_with(' ');
        self.token = match word {
            "TIME" if spaced => {
                self.rest = &self.rest[1..];
                let is_time =
                    |c: char| c.is_ascii_digit() || "-T:+Z.".contains(c);
                self.text = self.take(is_time).into();
                let time = parse_rfc3339(&self.text);
                self.check_time(time, "TIME", "timestamp")?;
                Token::Time
            }
            "DATE" if spaced => {
                self.rest = &self.rest[1..];
                self.text = self.take(|c| c.is_ascii_digit() || c == '-').into();
                let time = parse_date(&self.text);
                self.check_time(time, "DATE", "datestamp")?;
                Token::Date
            }
            "AND" => Token::And,
            "OR" => Token::Or,
            "EXISTS" => Token::Exists,
            "CONTAINS" => Token::Contains,
            _ => Token::Tag,
        };
        Ok(())
    }

    fn check_time(
        &self,
        time: Option<Time>,
        label: &str,
        kind: &str,
    ) -> Result<(), String> {
        let text = &self.text;
        // Go has a year 0, a leap year.
        if time.is_none() && !text.starts_with("0000-") {
            return Err(format!("invalid {label} value: {text:?}"));
        }
        let year = &text[..4];
        match ("1000"..="2999").contains(&year) {
            true => Ok(()),
            false => {
                let year = year.trim_start_matches('0');
                let year = if year.is_empty() { "0" } else { year };
                Err(format!("{kind} year {year} out of range"))
            }
        }
    }

    fn take(&mut self, wanted: impl Fn(char) -> bool) -> &'a str {
        let end = self.rest.find(|c| !wanted(c)).unwrap_or(self.rest.len());
        let (taken, rest) = self.rest.split_at(end);
        self.rest = rest;
        taken
    }

    fn invalid(&mut self, c: char) -> Result<(), String> {
        self.rest = &self.rest[c.len_utf8()..];
        Err(format!("invalid input {c} at offset {}", self.offset()))
    }
}

fn is_tag_char(c: char) -> bool {
    !c.is_whitespace() && !"\\()\"'=><".contains(c)
}

/// Builds the terms of an `AND`. Neighboring conditions stay together.
#[derive(Default)]
struct Conjunction {
    conditions: Vec<Condition>,
    terms: Vec<Query>,
    mixed: bool,
}

impl Conjunction {
    fn add(&mut self, query: Query) {
        match query {
            Query::All(conditions) => self.conditions.extend(conditions),
            Query::And(terms) => {
                terms.into_iter().for_each(|term| self.add(term))
            }
            Query::Or(_) => {
                self.mixed = true;
                self.flush();
                self.terms.push(query);
            }
        }
    }

    fn flush(&mut self) {
        if self.mixed && !self.conditions.is_empty() {
            let conditions = std::mem::take(&mut self.conditions);
            self.terms.push(Query::All(conditions));
        }
    }

    fn finish(mut self) -> Query {
        self.flush();
        match (self.mixed, self.terms.len()) {
            (false, _) => Query::All(self.conditions),
            (true, 1) => self.terms.remove(0),
            (true, _) => Query::And(self.terms),
        }
    }
}

#[cfg(test)]
#[path = "query_test.rs"]
mod tests;
