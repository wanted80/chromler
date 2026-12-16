//! Host configuration and Docker orchestration for Chromler.

mod cli;
mod configuration;
mod crawl;
mod dashboard;
mod deployment;
mod docker;
mod error;
mod files;
mod install;
mod operations;
mod terminal;

pub use error::Error;

use clap::Parser;
use cli::{Cli, Command, ConfigCommand, Group};
use deployment::{Deployment, Ownership};

/// Parse host arguments and execute the selected Chromler command.
///
/// # Errors
///
/// Returns an error if arguments, deployment files, or a Docker operation are invalid.
pub fn run() -> Result<(), Error> {
    let cli = Cli::parse();
    match cli.command {
        Command::Config {
            command:
                Some(
                    command @ (ConfigCommand::List
                    | ConfigCommand::Describe { .. }
                    | ConfigCommand::Example),
                ),
        } => {
            let deployment = Deployment::new(cli.dir, false)?;
            configuration::reference(Some(&deployment.path), command)
        }
        command => {
            let deployment = Deployment::new(cli.dir, matches!(command, Command::Install(_)))?;
            dispatch(&deployment, command)
        }
    }
}

fn dispatch(deployment: &Deployment, command: Command) -> Result<(), Error> {
    match command {
        Command::Install(options) => install::install(deployment, options),
        Command::Config { command } => configuration::configure(deployment, command),
        Command::Uninstall => install::uninstall(deployment),
        Command::Update { image, yes } => install::update(deployment, image, yes),
        Command::PruneImages {
            all,
            older_than,
            force,
        } => operations::prune(all, older_than, force),
        command => {
            deployment.require_files()?;
            let _lock = if matches!(
                command,
                Command::Logs { .. }
                    | Command::Dashboard
                    | Command::Status
                    | Command::Crawl(_)
                    | Command::Outdated
            ) {
                None
            } else {
                Some(deployment.lock()?)
            };
            let ownership = match command {
                Command::Start
                | Command::Apply { .. }
                | Command::Validate
                | Command::Check { .. }
                | Command::Restart { .. }
                | Command::SwapPools => Ownership::Reserve,
                Command::Down { .. } => Ownership::Preserve,
                _ => Ownership::Check,
            };
            deployment.check_project_owner(ownership)?;
            match command {
                Command::Start => operations::apply(deployment, Group::All),
                Command::Apply { group } => operations::apply(deployment, group),
                Command::Pull => deployment.compose(&[
                    "pull",
                    "vpn-config",
                    "vpn",
                    "worker",
                    "http-vpn-config",
                    "http-vpn",
                ]),
                Command::Validate => operations::validate(deployment),
                Command::Check { role } => operations::check(deployment, role),
                Command::Crawl(options) => crawl::submit(deployment, options),
                Command::Restart { role } => operations::restart(deployment, role),
                Command::SwapPools => operations::swap(deployment),
                Command::Stop { group } => operations::stop(deployment, group),
                Command::Down {
                    remove_orphans,
                    prune_images,
                } => operations::down(deployment, remove_orphans, prune_images),
                Command::Status => dashboard::print_status(deployment),
                Command::Outdated => install::outdated(deployment),
                Command::Dashboard => dashboard::open(deployment),
                Command::Logs { service } => operations::logs(deployment, service),
                Command::Browser { command } => operations::browser(deployment, command),
                _ => Err(Error::input("Unknown operational command")),
            }
        }
    }
}
