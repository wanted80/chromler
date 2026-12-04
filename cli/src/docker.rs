use crate::error::{Error, Result};
use std::io::{Seek, Write};
use std::process::{Command, Stdio};

pub(crate) fn command() -> Command {
    Command::new("docker")
}

pub(crate) fn offline_node(image: &str, stdin: bool) -> Command {
    let mut command = command();
    command.args([
        "run",
        "--rm",
        "--pull",
        "never",
        "--network",
        "none",
        "--read-only",
        "--cap-drop",
        "ALL",
        "--security-opt",
        "no-new-privileges:true",
    ]);
    if stdin {
        command.arg("-i");
    }
    command.args(["--entrypoint", "node", image]);
    command
}

pub(crate) fn run(mut command: Command, action: &str) -> Result<()> {
    let status = command.status().map_err(|error| Error::io(action, error))?;
    if status.success() {
        Ok(())
    } else {
        Err(Error::docker(format!("{action} failed ({status}).")))
    }
}

pub(crate) fn capture(mut command: Command, action: &str) -> Result<String> {
    let output = command
        .stderr(Stdio::inherit())
        .output()
        .map_err(|error| Error::io(action, error))?;
    if !output.status.success() {
        return Err(Error::docker(format!(
            "{action} failed ({}).",
            output.status
        )));
    }
    String::from_utf8(output.stdout)
        .map_err(|_| Error::docker(format!("{action} returned invalid text.")))
}

pub(crate) fn exchange(mut command: Command, action: &str, input: &[u8]) -> Result<String> {
    command.stdin(input_stream(action, input)?);
    capture(command, action)
}

pub(crate) fn input_stream(action: &str, input: &[u8]) -> Result<Stdio> {
    // Open a temporary stream first so the child can read and write independently.
    let mut stream = tempfile::tempfile().map_err(|error| Error::io(action, error))?;
    stream
        .write_all(input)
        .map_err(|error| Error::io(action, error))?;
    stream.rewind().map_err(|error| Error::io(action, error))?;
    Ok(stream.into())
}
