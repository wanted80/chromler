//! Process entry point for the Chromler host CLI.

use std::process::ExitCode;

fn main() -> ExitCode {
    match chromler_cli::run() {
        Ok(()) => ExitCode::SUCCESS,
        Err(error) => {
            eprintln!("{error}");
            ExitCode::from(error.exit_code())
        }
    }
}
