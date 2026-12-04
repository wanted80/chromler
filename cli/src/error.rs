use std::fmt;
use std::io;

/// A Chromler error with a stable process exit category.
#[derive(Debug)]
pub struct Error {
    kind: Kind,
    message: String,
}

#[derive(Debug)]
enum Kind {
    Input = 2,
    Config = 3,
    Io = 4,
    Docker = 5,
}

pub(crate) type Result<T> = std::result::Result<T, Error>;

impl Error {
    /// Exit code for the error category.
    pub fn exit_code(&self) -> u8 {
        match self.kind {
            Kind::Input => 2,
            Kind::Config => 3,
            Kind::Io => 4,
            Kind::Docker => 5,
        }
    }

    pub(crate) fn input(message: impl Into<String>) -> Self {
        Self::new(Kind::Input, message)
    }

    pub(crate) fn config(message: impl Into<String>) -> Self {
        Self::new(Kind::Config, message)
    }

    pub(crate) fn io(action: &str, error: io::Error) -> Self {
        Self::new(Kind::Io, format!("{action}: {error}"))
    }

    pub(crate) fn docker(message: impl Into<String>) -> Self {
        Self::new(Kind::Docker, message)
    }

    fn new(kind: Kind, message: impl Into<String>) -> Self {
        Self {
            kind,
            message: message.into(),
        }
    }
}

impl fmt::Display for Error {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        out.write_str(&self.message)
    }
}

impl std::error::Error for Error {}
