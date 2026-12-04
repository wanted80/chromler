use std::env;
use std::io::{self, IsTerminal};

pub(crate) fn progress(label: &str, detail: &str) {
    if io::stderr().is_terminal() && env::var_os("NO_COLOR").is_none_or(|value| value.is_empty()) {
        eprintln!("  \x1b[1;96m{label:>10}\x1b[0m  {detail}");
    } else {
        eprintln!("  {label:>10}  {detail}");
    }
}
