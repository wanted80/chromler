use super::read;
use crate::cli::InstallOptions;
use crate::deployment;
use crate::docker;
use crate::error::{Error, Result};
use crate::files;
use crate::terminal;
use std::fs;
use std::io::{self, IsTerminal, Write};
use std::path::{Path, PathBuf};

const PROVIDERS: &[&str] = &[
    "airvpn",
    "fastestvpn",
    "ivpn",
    "mullvad",
    "nordvpn",
    "protonvpn",
    "surfshark",
    "windscribe",
];

pub(super) struct Credentials {
    provider: String,
    country: String,
    browser: Option<PathBuf>,
    http_provider: String,
    http_country: String,
    http: Option<PathBuf>,
}

impl Credentials {
    pub(super) fn separate_http(&self) -> Option<&Path> {
        self.http
            .as_deref()
            .filter(|path| Some(*path) != self.browser.as_deref())
    }
}

pub(super) fn credentials(options: &InstallOptions) -> Result<Credentials> {
    let interactive = !options.non_interactive && io::stdin().is_terminal();
    if options.http_only {
        let provider = ask(
            interactive,
            "HTTP VPN provider",
            options.http_provider.as_deref(),
            "airvpn",
        )?;
        verify_provider(&provider)?;
        let country = ask(
            interactive,
            "HTTP VPN country",
            options.http_country.as_deref(),
            "Sweden",
        )?;
        let http = match &options.http_wireguard {
            Some(path) => path.clone(),
            None if interactive => expand_home(&ask(true, "HTTP WireGuard file", None, "")?)?,
            None => return Err(Error::input("--http-only requires --http-wireguard FILE.")),
        };
        check_credential(&http)?;
        return Ok(Credentials {
            provider: provider.clone(),
            country: "Netherlands".to_owned(),
            browser: None,
            http_provider: provider,
            http_country: country,
            http: Some(http),
        });
    }
    if options.non_interactive && options.wireguard.is_none() {
        return Err(Error::input("--non-interactive requires --wireguard FILE."));
    }
    if !interactive && options.wireguard.is_none() {
        return Err(Error::input(
            "Supply --wireguard FILE or run install in a terminal.",
        ));
    }
    if interactive && options.provider.is_none() {
        terminal::progress(
            "Setup",
            &format!("Supported providers: {}", PROVIDERS.join(", ")),
        );
    }
    let provider = ask(
        interactive,
        "Browser VPN provider",
        options.provider.as_deref(),
        "airvpn",
    )?;
    verify_provider(&provider)?;
    let country = ask(
        interactive,
        "Browser VPN country",
        options.country.as_deref(),
        "Netherlands",
    )?;
    let browser = match &options.wireguard {
        Some(path) => path.clone(),
        None => expand_home(&ask(true, "WireGuard file", None, "")?)?,
    };
    check_credential(&browser)?;
    let http_provider = ask(
        interactive,
        "Separate HTTP VPN provider",
        options.http_provider.as_deref(),
        "disabled",
    )?;
    if http_provider == "disabled" {
        if options.http_wireguard.is_some() || options.http_country.is_some() {
            return Err(Error::input("HTTP options require --http-provider."));
        }
        return Ok(Credentials {
            http_provider: provider.clone(),
            provider,
            country,
            browser: Some(browser),
            http_country: "Sweden".to_owned(),
            http: None,
        });
    }
    verify_provider(&http_provider)?;
    let http_country = ask(
        interactive,
        "HTTP VPN country",
        options.http_country.as_deref(),
        "Sweden",
    )?;
    let http = match &options.http_wireguard {
        Some(path) => path.clone(),
        None => {
            let input = ask(
                interactive,
                "HTTP WireGuard file (empty shares the browser credential)",
                None,
                "",
            )?;
            if input.is_empty() {
                browser.clone()
            } else {
                expand_home(&input)?
            }
        }
    };
    check_credential(&http)?;
    Ok(Credentials {
        provider,
        country,
        browser: Some(browser),
        http_provider,
        http_country,
        http: Some(http),
    })
}

fn verify_provider(name: &str) -> Result<()> {
    if PROVIDERS.contains(&name) {
        Ok(())
    } else {
        Err(Error::input(format!(
            "Choose a provider from {}.",
            PROVIDERS.join(", ")
        )))
    }
}

fn check_credential(path: &Path) -> Result<()> {
    let meta = fs::metadata(path).map_err(|error| Error::io("Read WireGuard file", error))?;
    if !meta.is_file() || meta.len() == 0 || meta.len() > 262_144 {
        return Err(Error::input(
            "The WireGuard file must be a readable regular file of up to 256 KiB.",
        ));
    }
    fs::File::open(path).map_err(|error| Error::io("Open WireGuard file", error))?;
    Ok(())
}

fn expand_home(input: &str) -> Result<PathBuf> {
    input.strip_prefix("~/").map_or_else(
        || Ok(input.into()),
        |rest| Ok(deployment::home()?.join(rest)),
    )
}

fn ask(interactive: bool, label: &str, value: Option<&str>, fallback: &str) -> Result<String> {
    if let Some(value) = value {
        return Ok(value.to_owned());
    }
    if !interactive {
        return Ok(fallback.to_owned());
    }
    let mut stderr = io::stderr().lock();
    write!(stderr, "  {label} [{fallback}] ")
        .and_then(|()| stderr.flush())
        .map_err(|error| Error::io("Write setup prompt", error))?;
    drop(stderr);
    let mut value = String::new();
    if io::stdin()
        .read_line(&mut value)
        .map_err(|error| Error::io("Read setup answer", error))?
        == 0
    {
        return Err(Error::input(
            "Setup input ended. Use --non-interactive to supply options in advance.",
        ));
    }
    let value = value.trim();
    Ok(if value.is_empty() {
        fallback.to_owned()
    } else {
        value.to_owned()
    })
}

pub(super) fn write_configuration(
    image: &str,
    payload: &Path,
    credentials: &Credentials,
) -> Result<()> {
    let secrets = payload.join("secrets");
    fs::create_dir(&secrets).map_err(|error| Error::io("Create credentials directory", error))?;
    if let Some(browser) = &credentials.browser {
        files::copy(browser, &secrets.join("wireguard.conf"), 0o600)?;
    }
    if let Some(http) = credentials.separate_http() {
        files::copy(http, &secrets.join("http-wireguard.conf"), 0o600)?;
    }
    let mut command = docker::offline_node(image, true);
    // Send credentials on stdin so they never appear in the container configuration or command line.
    const GENERATE: &str = r#"
import { readFileSync } from 'node:fs';
import { installationConfig } from '/app/build/install-config.js';
try {
  const { args, browser, http } = JSON.parse(readFileSync(0, 'utf8'));
  process.stdout.write(installationConfig(args, browser, http ?? undefined));
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}
"#;
    command.args(["--input-type=module", "-e", GENERATE]);
    let inputs = serde_json::json!({
        "args": [credentials.provider.as_str(), credentials.country.as_str(),
                if credentials.http.is_some() { "true" } else { "false" },
                credentials.http_provider.as_str(), credentials.http_country.as_str()],
        "browser": credentials.browser.as_ref().map(|_| read(&secrets.join("wireguard.conf"), "Read staged credential")).transpose()?,
        "http": credentials.separate_http().map(|_| read(&secrets.join("http-wireguard.conf"), "Read staged credential")).transpose()?,
    });
    let config = docker::exchange(
        command,
        "Generate deployment configuration",
        inputs.to_string().as_bytes(),
    )?;
    files::write(&payload.join("config.jsonc"), config.as_bytes(), 0o644)
}
