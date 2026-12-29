use clap::builder::styling::{AnsiColor, Effects, Styles};
use clap::{Args, Parser, Subcommand, ValueEnum};
use std::path::PathBuf;

const HELP_STYLES: Styles = Styles::styled()
    .header(AnsiColor::BrightCyan.on_default().effects(Effects::BOLD))
    .usage(AnsiColor::BrightCyan.on_default().effects(Effects::BOLD))
    .literal(AnsiColor::BrightGreen.on_default())
    .placeholder(AnsiColor::Cyan.on_default())
    .valid(AnsiColor::BrightGreen.on_default())
    .invalid(AnsiColor::BrightRed.on_default())
    .error(AnsiColor::BrightRed.on_default().effects(Effects::BOLD));

#[derive(Parser)]
#[command(
    name = "chromler",
    version,
    about = "Chromler · browser automation with Docker",
    after_help = "Get started with chromler install, then chromler start.\nExplore settings with chromler config list.",
    styles = HELP_STYLES,
    arg_required_else_help = true
)]
pub(crate) struct Cli {
    /// Deployment directory (defaults to the user's Chromler data directory).
    #[arg(long, global = true)]
    pub(crate) dir: Option<PathBuf>,
    #[command(subcommand)]
    pub(crate) command: Command,
}

#[derive(Subcommand)]
pub(crate) enum Command {
    /// Install Chromler from a release image or source checkout.
    Install(InstallOptions),
    /// Update to the latest stable Chromler release or refresh a custom image or source build.
    Update {
        /// Apply this image directly, for example to roll back to a specific release.
        image: Option<String>,
        /// Accept the latest release without prompting.
        #[arg(short, long)]
        yes: bool,
    },
    /// Compare the installed version with the latest stable release without pulling it.
    Outdated,
    /// Remove the managed launcher and containers while preserving configuration and volumes.
    Uninstall,
    /// Inspect or edit the worker's JSONC configuration.
    Config {
        #[command(subcommand)]
        command: Option<ConfigCommand>,
    },
    /// Start services and verify the VPN exit.
    Start,
    /// Apply settings to the selected services.
    Apply {
        #[arg(value_enum, default_value = "all")]
        group: Group,
    },
    /// Validate configuration and VPN credentials offline.
    Validate,
    /// Verify the specified VPN health and exit.
    Check {
        #[arg(value_enum, default_value = "browser")]
        role: Role,
    },
    /// Submit a crawl to the running worker and write its result to stdout.
    Crawl(CrawlOptions),
    /// Reconnect the specified VPN with its applied settings.
    Restart {
        #[arg(value_enum, default_value = "browser")]
        role: Role,
    },
    /// Apply a country-pool swap after stopping both tunnels.
    SwapPools,
    /// Print cached VPN, worker, and queue status.
    Status,
    /// Open the live terminal dashboard.
    Dashboard,
    /// Follow service logs.
    Logs {
        #[arg(value_enum)]
        service: Option<Service>,
    },
    /// Manage the worker's browser installation.
    Browser {
        #[command(subcommand)]
        command: BrowserCommand,
    },
    /// Stop services while preserving state.
    Stop {
        #[arg(value_enum, default_value = "all")]
        group: StopGroup,
    },
    /// Remove deployment containers and networks while preserving volumes.
    Down {
        #[arg(long)]
        remove_orphans: bool,
        #[arg(long)]
        prune_images: bool,
    },
    /// Download the selected images.
    Pull,
    /// Prune unused Docker images on this daemon.
    PruneImages {
        #[arg(long)]
        all: bool,
        #[arg(long, default_value_t = 168, value_parser = clap::value_parser!(u64).range(1..))]
        older_than: u64,
        #[arg(long)]
        force: bool,
    },
}

#[derive(Args)]
pub(crate) struct CrawlOptions {
    /// HTTPS page, JSON document or image URL.
    pub(crate) url: String,
    /// Exact permitted HTTPS origin. Repeat for permitted redirects.
    #[arg(long = "allow-origin", required = true)]
    pub(crate) allowed_origins: Vec<String>,
    /// Wait for this CSS selector on a page.
    #[arg(long)]
    pub(crate) expected_selector: Option<String>,
    /// Capture the original JSON document before Chromium renders it.
    #[arg(long, value_parser = ["json"], conflicts_with = "expected_selector")]
    pub(crate) response_type: Option<String>,
    /// Limit navigation time in milliseconds.
    #[arg(long)]
    pub(crate) timeout_ms: Option<u32>,
    /// Additional main-document blocked status. Repeat to select more than one.
    #[arg(long = "extra-block-status")]
    pub(crate) extra_block_statuses: Vec<u16>,
    /// Wrap the content in a JSON object with timing and upstream status.
    #[arg(long)]
    pub(crate) json: bool,
}

#[derive(Args, Default)]
pub(crate) struct InstallOptions {
    /// Image tag or digest. Defaults to the latest public release.
    #[arg(long, conflicts_with = "build")]
    pub(crate) image: Option<String>,
    /// Build chromler:local from this checkout.
    #[arg(long, value_name = "CHECKOUT")]
    pub(crate) build: Option<PathBuf>,
    #[arg(long)]
    pub(crate) bin_dir: Option<PathBuf>,
    #[arg(long)]
    pub(crate) non_interactive: bool,
    /// Install just the HTTP proxy using the HTTP provider and WireGuard options.
    #[arg(long, conflicts_with_all = ["provider", "country", "wireguard"])]
    pub(crate) http_only: bool,
    #[arg(long)]
    pub(crate) provider: Option<String>,
    #[arg(long)]
    pub(crate) country: Option<String>,
    #[arg(long)]
    pub(crate) wireguard: Option<PathBuf>,
    #[arg(long)]
    pub(crate) http_provider: Option<String>,
    #[arg(long)]
    pub(crate) http_country: Option<String>,
    #[arg(long)]
    pub(crate) http_wireguard: Option<PathBuf>,
}

#[derive(Subcommand)]
pub(crate) enum ConfigCommand {
    /// Print the saved JSONC.
    Show {
        /// Resolve defaults and feature settings, then print the complete configuration as JSON.
        #[arg(long)]
        effective: bool,
    },
    /// Print the complete annotated configuration example.
    Example,
    /// List configurable keys with descriptions.
    List,
    /// Show the schema, limits, and default for a dotted key.
    Describe { key: String },
    /// Read the effective value of a dotted key, including defaults.
    Get { key: String },
    /// Set a dotted key. Values accept JSON literals or plain strings.
    Set { key: String, value: String },
    /// Remove an override and use the schema default.
    Unset { key: String },
    /// Open the saved file in the configured editor.
    Edit,
}

#[derive(Clone, Copy, ValueEnum)]
pub(crate) enum Role {
    Browser,
    Http,
}

#[derive(Clone, Copy, ValueEnum)]
pub(crate) enum Group {
    All,
    Chromler,
    Browser,
    Http,
    Debug,
}

#[derive(Clone, Copy, ValueEnum)]
pub(crate) enum StopGroup {
    All,
    Browser,
    Http,
}

#[derive(Clone, Copy, ValueEnum)]
pub(crate) enum Service {
    Worker,
    Vpn,
    HttpVpn,
}

#[derive(Subcommand)]
pub(crate) enum BrowserCommand {
    Status,
    Download,
    Update {
        #[arg(long)]
        outside_window: bool,
    },
    Rollback {
        #[arg(long)]
        outside_window: bool,
    },
}
