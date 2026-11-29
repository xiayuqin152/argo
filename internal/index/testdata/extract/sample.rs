use std::fmt;

pub const MAX_RULES: usize = 128;
static mut COUNTER: u64 = 0;

/// struct FakeInDoc {}
#[derive(Debug, Clone)]
pub struct Rule<'a> {
    pub name: &'a str,
    level: u8,
}

pub enum Level {
    Media,
    Budget(u8),
    Dynamic { weight: f64 },
}

pub trait Matcher {
    fn matches(&self, input: &str) -> bool;
}

impl<'a> Rule<'a> {
    pub fn new(name: &'a str) -> Self {
        let c = 'x';
        Rule { name, level: 0 }
    }
}

impl<T: fmt::Display> Matcher for crate::wrap::Wrapper<T> {
    fn matches(&self, input: &str) -> bool { true }
}

pub(crate) async fn fetch(url: &str) -> Result<(), Error> { Ok(()) }

macro_rules! rule {
    ($n:expr) => { Rule::new($n) };
}

mod inner {
    pub fn helper() {}
}
type Map = std::collections::HashMap<String, Rule<'static>>;
