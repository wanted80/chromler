use crate::cli::{BrowserCommand, Group, Role, Service, StopGroup};
use crate::configuration::read_for_validation;
use crate::deployment::Deployment;
use crate::docker;
use crate::error::{Error, Result};

const FLAGS: &str = r#"
import { readFileSync } from "node:fs";
import { parseRuntimeConfig } from "/app/build/runtime-config.js";
let config;
try { config = parseRuntimeConfig(readFileSync(0, "utf8")); }
catch (error) { console.error(error.message); process.exit(1); }
console.log([
  config.vpns.browser.enabled === undefined ? "legacy" : Number(config.vpns.browser.enabled),
  Number(config.vpns.http.enabled),
  Math.ceil(config.setup.serviceWaitTimeoutMs / 1000)
].join(":"));
"#;

const VPN_SETTINGS: &str = r#"
test -f /gluetun/wireguard/ready
test -s /run/vpn-status/applied.json
address=127.0.0.1:8000
if [ "$1" = http ]; then address=0.0.0.0:8000; fi
for setting in VPN_TYPE=wireguard HEALTH_RESTART_VPN=on PUBLICIP_FILE=/run/vpn-status/ip HTTP_CONTROL_SERVER_ADDRESS=$address; do
  tr "\000" "\n" < /proc/1/environ | grep -Fqx "$setting"
done
tr "\000" "\n" < /proc/1/environ | grep -Eq '^VPN_SERVICE_PROVIDER=(airvpn|fastestvpn|ivpn|mullvad|nordvpn|protonvpn|surfshark|windscribe)$'
test -f /gluetun/wireguard/control-auth.toml
if [ "$1" = browser ]; then
  grep -Fq 'routes = ["GET /v1/vpn/status", "PUT /v1/vpn/status"]' /gluetun/wireguard/control-auth.toml
else
  test -r /gluetun/wireguard/health.sh
fi
tr "\000" "\n" < /proc/1/environ | grep -Fqx HTTP_CONTROL_SERVER_AUTH_CONFIG_FILEPATH=/gluetun/wireguard/control-auth.toml
"#;

impl Role {
    fn service(self) -> &'static str {
        match self {
            Self::Browser => "vpn",
            Self::Http => "http-vpn",
        }
    }

    fn name(self) -> &'static str {
        match self {
            Self::Browser => "browser",
            Self::Http => "http",
        }
    }
}

pub(crate) struct Operations<'a> {
    deployment: &'a Deployment,
    legacy: bool,
    browser: bool,
    http: bool,
    wait: u32,
}

impl<'a> Operations<'a> {
    fn load(deployment: &'a Deployment) -> Result<Self> {
        let (image, path) = deployment.configuration_input()?;
        let path = path
            .canonicalize()
            .map_err(|error| Error::io("Locate configuration", error))?;
        let (_, source) = read_for_validation(&path)?;
        Self::from_config(deployment, &image, source.as_bytes())
    }

    pub(crate) fn from_config(
        deployment: &'a Deployment,
        image: &str,
        source: &[u8],
    ) -> Result<Self> {
        let mut command = docker::offline_node(image, true);
        command.args(["--input-type=module", "-e", FLAGS]);
        let flags = docker::exchange(command, "Read service settings", source)?;
        let parts: Vec<_> = flags.trim().split(':').collect();
        let [browser @ ("0" | "1" | "legacy"), http @ ("0" | "1"), wait] = parts.as_slice() else {
            return Err(Error::config(
                "Invalid service flags from the configured image.",
            ));
        };
        let wait = wait
            .parse::<u32>()
            .ok()
            .filter(|value| *value > 0)
            .ok_or_else(|| Error::config("Invalid service wait timeout."))?;
        Ok(Self {
            deployment,
            legacy: *browser == "legacy",
            browser: *browser != "0",
            http: *http == "1",
            wait,
        })
    }

    // The launcher that began an update owns the deployment lock through application.
    // Select the target image's setup protocol before publishing any replacement files.
    pub(crate) fn check_bundle(&self, staged: &Deployment) -> Result<()> {
        let services = staged.capture(&["--profile", "*", "config", "--services"])?;
        let has = |name| services.lines().any(|line| line == name);
        if ![
            "vpn-config",
            "vpn",
            "worker",
            "http-vpn-config",
            "http-vpn",
            "http-vpn-check",
        ]
        .into_iter()
        .all(has)
            || has("browser-vpn-config") == self.legacy
            || has("vpn-release") == self.legacy
        {
            return Err(Error::config(
                "The target image and Compose setup services are incompatible.",
            ));
        }
        Ok(())
    }

    fn browser_setup(&self) -> &'static str {
        if self.legacy {
            "vpn-config"
        } else {
            "browser-vpn-config"
        }
    }

    fn wait_up(&self, replace: bool, services: &[&str]) -> Result<()> {
        let wait = self.wait.to_string();
        let mode = if replace {
            "--force-recreate"
        } else {
            "--no-recreate"
        };
        let mut args = vec![
            "up",
            "-d",
            "--no-deps",
            mode,
            "--no-build",
            "--pull",
            "never",
            "--wait",
            "--wait-timeout",
            &wait,
        ];
        args.extend(services);
        self.deployment.compose(&args)
    }

    fn health(&self, role: Role) -> Result<()> {
        self.require_managed(role)?;
        let [program, argument] = match role {
            Role::Browser => ["/gluetun-entrypoint", "healthcheck"],
            Role::Http => ["/bin/sh", "/gluetun/wireguard/health.sh"],
        };
        self.deployment
            .compose(&["exec", "-T", role.service(), program, argument])
    }

    fn require_managed(&self, role: Role) -> Result<()> {
        self.deployment
            .compose(&[
                "exec",
                "-T",
                role.service(),
                "sh",
                "-ec",
                VPN_SETTINGS,
                "sh",
                role.name(),
            ])
            .map_err(|_| {
                Error::docker(format!(
                    "The {} VPN lacks required runtime settings. Run chromler apply {}.",
                    role.name(),
                    role.name()
                ))
            })
    }

    fn check(&self, role: Role) -> Result<()> {
        self.health(role)?;
        let wait = format!("--wait-ms={}", u64::from(self.wait) * 1000);
        if matches!(role, Role::Http)
            && self
                .deployment
                .capture(&["ps", "--status", "running", "--quiet", "worker"])?
                .trim()
                .is_empty()
        {
            return self.deployment.compose(&[
                "run",
                "--rm",
                "--no-deps",
                "-T",
                "--pull",
                "never",
                "http-vpn-check",
                &wait,
            ]);
        }
        operator(
            self.deployment,
            &["check-vpn", &format!("--role={}", role.name()), &wait],
        )
    }

    fn validate(&self) -> Result<()> {
        let service = match (self.browser, self.http) {
            (true, true) => "vpn-config",
            (true, false) => self.browser_setup(),
            (false, true) => "http-vpn-config",
            (false, false) => "vpn-release",
        };
        setup(self.deployment, service, "validate")
    }

    fn browser(&self) -> Result<()> {
        if !self.browser {
            setup(self.deployment, "vpn-release", "validate-disable-browser")?;
        }
        self.deployment.compose(&["stop", "worker", "vpn"])?;
        if !self.browser {
            return setup(self.deployment, "vpn-release", "disable-browser");
        }
        setup(self.deployment, self.browser_setup(), "browser")?;
        self.wait_up(true, &["vpn"])?;
        self.wait_up(true, &["worker"])?;
        self.check(Role::Browser)
    }

    fn http(&self) -> Result<()> {
        let release = if self.legacy {
            "http-vpn-config"
        } else {
            "vpn-release"
        };
        if !self.http {
            setup(self.deployment, release, "validate-disable-http")?;
        }
        self.deployment.compose(&["stop", "http-vpn"])?;
        if !self.http {
            return setup(self.deployment, release, "disable-http");
        }
        setup(self.deployment, "http-vpn-config", "http")?;
        self.wait_up(true, &["http-vpn"])?;
        self.check(Role::Http)
    }

    pub(crate) fn apply_all(&self) -> Result<()> {
        // The old validator checks the retained HTTP reservation even when HTTP is disabled.
        if self.legacy && !self.http {
            self.http()?;
            self.validate()?;
            return self.browser();
        }
        self.validate()?;
        // Release the disabled pool before reusing its countries on the other VPN.
        if self.http {
            self.browser()?;
            self.http()
        } else {
            self.http()?;
            self.browser()
        }
    }
}

fn setup(deployment: &Deployment, service: &str, action: &str) -> Result<()> {
    deployment.compose(&[
        "run",
        "--rm",
        "--no-deps",
        "-T",
        "--env",
        "CHROMLER_ADOPT_LEGACY=1",
        "--pull",
        "never",
        service,
        action,
    ])
}

fn operator(deployment: &Deployment, args: &[&str]) -> Result<()> {
    let mut command = vec!["exec", "-T", "worker", "node", "/app/build/operator.js"];
    command.extend(args);
    deployment.compose(&command)
}

pub(crate) fn apply(deployment: &Deployment, group: Group) -> Result<()> {
    let ops = Operations::load(deployment)?;
    match group {
        Group::All => ops.apply_all(),
        Group::Browser => {
            if ops.browser {
                setup(deployment, "browser-vpn-config", "validate-browser")?;
            }
            ops.browser()
        }
        Group::Http => {
            if ops.http {
                setup(deployment, "http-vpn-config", "validate-http")?;
            }
            ops.http()
        }
        Group::Chromler | Group::Debug => {
            if !ops.browser {
                return Err(Error::config("The browser VPN is disabled."));
            }
            ops.health(Role::Browser)?;
            ops.wait_up(true, &["worker"])?;
            ops.check(Role::Browser)
        }
    }
}

pub(crate) fn validate(deployment: &Deployment) -> Result<()> {
    Operations::load(deployment)?.validate()
}

pub(crate) fn check(deployment: &Deployment, role: Role) -> Result<()> {
    Operations::load(deployment)?.check(role)
}

pub(crate) fn restart(deployment: &Deployment, role: Role) -> Result<()> {
    let ops = Operations::load(deployment)?;
    let service = role.service();
    if deployment
        .capture(&["ps", "-q", service])?
        .trim()
        .is_empty()
    {
        return Err(Error::docker(
            "VPN is not running. Use chromler start or apply.",
        ));
    }
    ops.require_managed(role)?;
    if matches!(role, Role::Browser) {
        deployment.compose(&["stop", "worker"])?;
    }
    deployment.compose(&["restart", "--no-deps", service])?;
    ops.wait_up(false, &[service])?;
    if matches!(role, Role::Browser) {
        ops.wait_up(true, &["worker"])?;
    }
    ops.check(role)
}

pub(crate) fn swap(deployment: &Deployment) -> Result<()> {
    let ops = Operations::load(deployment)?;
    if !ops.browser || !ops.http {
        return Err(Error::config(
            "swap-pools requires both VPNs to be enabled.",
        ));
    }
    setup(deployment, "vpn-config", "validate-both")?;
    deployment.compose(&["stop", "worker", "vpn", "http-vpn"])?;
    setup(deployment, "vpn-config", "offline-both")?;
    ops.wait_up(true, &["vpn", "http-vpn"])?;
    ops.wait_up(true, &["worker"])?;
    ops.check(Role::Browser)?;
    ops.check(Role::Http)
}

pub(crate) fn stop(deployment: &Deployment, group: StopGroup) -> Result<()> {
    deployment.compose(match group {
        StopGroup::All => &["stop", "worker", "vpn", "http-vpn"],
        StopGroup::Browser => &["stop", "worker", "vpn"],
        StopGroup::Http => &["stop", "http-vpn"],
    })
}

pub(crate) fn prune(all: bool, hours: u64, force: bool) -> Result<()> {
    println!("Pruning Docker images more than {hours} hours old across all projects.");
    let mut command = docker::command();
    command.args(["image", "prune", "--filter", &format!("until={hours}h")]);
    if all {
        command.arg("--all");
    }
    if force {
        command.arg("--force");
    }
    docker::run(command, "Prune images")
}

pub(crate) fn down(deployment: &Deployment, orphans: bool, prune_images: bool) -> Result<()> {
    let mut args = vec!["down"];
    if orphans {
        args.push("--remove-orphans");
    }
    deployment.compose(&args)?;
    if prune_images {
        prune(false, 168, false)?;
    }
    Ok(())
}

pub(crate) fn logs(deployment: &Deployment, service: Option<Service>) -> Result<()> {
    let mut args = vec!["logs", "--follow", "--tail", "100"];
    if let Some(service) = service {
        args.push(match service {
            Service::Worker => "worker",
            Service::Vpn => "vpn",
            Service::HttpVpn => "http-vpn",
        });
    } else {
        args.extend(["worker", "vpn", "http-vpn"]);
    }
    deployment.compose(&args)
}

pub(crate) fn browser(deployment: &Deployment, command: BrowserCommand) -> Result<()> {
    let args: &[&str] = match command {
        BrowserCommand::Status => &["status"],
        BrowserCommand::Download => &["update", "--download-only"],
        BrowserCommand::Update {
            outside_window: false,
        } => &["update"],
        BrowserCommand::Update {
            outside_window: true,
        } => &["update", "--outside-window"],
        BrowserCommand::Rollback {
            outside_window: false,
        } => &["rollback"],
        BrowserCommand::Rollback {
            outside_window: true,
        } => &["rollback", "--outside-window"],
    };
    operator(deployment, args)
}
