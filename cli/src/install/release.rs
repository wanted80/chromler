use super::{RELEASE, valid_digest};
use crate::deployment::Deployment;
use crate::docker;
use crate::error::{Error, Result};
use crate::terminal;
use std::fmt;
use std::io::{self, Write};

pub(super) fn official(image: &str) -> bool {
    image
        .strip_prefix(RELEASE)
        .is_some_and(|suffix| suffix.is_empty() || suffix.starts_with([':', '@']))
}

#[derive(Clone, Copy, Eq, Ord, PartialEq, PartialOrd)]
struct Version([u64; 3]);

impl fmt::Display for Version {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        let [major, minor, patch] = self.0;
        write!(out, "{major}.{minor}.{patch}")
    }
}

fn version(text: &str) -> Result<Version> {
    let invalid = || Error::docker("Expected a Chromler image version in x.y.z format.");
    let mut parts = text.split('.');
    let mut numbers = [0; 3];
    for number in &mut numbers {
        let part = parts.next().ok_or_else(invalid)?;
        if !part.bytes().all(|byte| byte.is_ascii_digit()) {
            return Err(invalid());
        }
        *number = part.parse().map_err(|_| invalid())?;
    }
    if parts.next().is_some() {
        return Err(invalid());
    }
    Ok(Version(numbers))
}

fn bundle_version(deployment: &Deployment) -> Result<Version> {
    // Every release ships this versioned template with the launcher, even when .env uses :latest.
    let template = super::optional_read(&deployment.path.join(".env.example"))?;
    let prefix = format!("CHROMLER_IMAGE={RELEASE}:");
    let label = template
        .lines()
        .find_map(|line| line.strip_prefix(&prefix))
        .and_then(|value| value.split_whitespace().next())
        .unwrap_or_default();
    version(label).map_err(|_| {
        Error::config("Invalid Chromler release version in the installed .env.example.")
    })
}

fn runtime_version(deployment: &Deployment, image: &str) -> Result<Option<Version>> {
    // A mutable tag can point to a newer build than the worker serving requests.
    let worker = deployment.capture(&["ps", "--status", "running", "--quiet", "worker"])?;
    let (kind, target) = if worker.trim().is_empty() {
        ("image", image)
    } else {
        ("container", worker.trim())
    };
    let mut command = docker::command();
    command.args([
        kind,
        "inspect",
        "--format",
        r#"{{index .Config.Labels "org.opencontainers.image.version"}}"#,
        target,
    ]);
    let output = command
        .output()
        .map_err(|error| Error::io("Read Chromler runtime version", error))?;
    if !output.status.success() {
        let error = String::from_utf8_lossy(&output.stderr);
        if kind == "image"
            && (error.contains("No such image:") || error.contains("No such object:"))
        {
            return Ok(None);
        }
        return Err(Error::docker(format!(
            "Cannot inspect the Chromler {kind} ({}). {}",
            output.status,
            error.trim()
        )));
    }
    version(String::from_utf8_lossy(&output.stdout).trim()).map(Some)
}

fn latest() -> Result<(Version, String)> {
    // Resolve the release once so a tag change during confirmation cannot change the approved image.
    let mut command = docker::command();
    command.args([
        "buildx", "imagetools", "inspect", &format!("{RELEASE}:latest"), "--format",
        r#"{{.Manifest.Digest}} {{range .Image}}{{index .Config.Labels "org.opencontainers.image.version"}} {{end}}"#,
    ]);
    let output = docker::capture(
        command,
        "Read the latest Chromler release with Docker Buildx",
    )?;
    // The template emits one space after each field. Keep empty platform labels.
    let mut fields = output.trim_end_matches(['\r', '\n']).split_terminator(' ');
    let digest = fields.next().unwrap_or_default();
    let label = fields.next().unwrap_or_default();
    if !valid_digest(digest) || label.is_empty() || fields.any(|other| other != label) {
        return Err(Error::docker(
            "Missing or inconsistent Chromler release metadata.",
        ));
    }
    Ok((version(label)?, format!("{RELEASE}@{digest}")))
}

struct Upgrade {
    component: &'static str,
    current: Version,
    target: Version,
    image: String,
}

fn available(
    deployment: &Deployment,
    image: &str,
    bundle: Option<Version>,
) -> Result<Option<Upgrade>> {
    let runtime = runtime_version(deployment, image)?;
    let installed = bundle
        .or(runtime)
        .ok_or_else(|| Error::docker("The configured Chromler image is missing locally."))?;
    terminal::progress("Release", "Checking the latest stable Chromler version");
    let (target, pinned) = latest()?;
    let active = runtime.unwrap_or(installed);
    if runtime.is_none() {
        println!("The configured Chromler image is missing locally.");
    } else if active != installed {
        println!(
            "Chromler CLI and deployment files are at {installed} and the runtime is at {active}."
        );
    }
    // Applying a release replaces both components, so neither may be newer than the target.
    let newer = installed.max(active);
    if newer > target {
        println!("Chromler {newer} is newer than the latest stable release {target}.");
        return Ok(None);
    }
    let current = installed.min(active);
    if current == target && runtime.is_some() {
        println!("Chromler {installed} is up to date.");
        return Ok(None);
    }
    let component = match installed.cmp(&active) {
        std::cmp::Ordering::Less => "Chromler deployment",
        std::cmp::Ordering::Greater => "Chromler runtime",
        std::cmp::Ordering::Equal => "Chromler",
    };
    Ok(Some(Upgrade {
        component,
        current,
        target,
        image: pinned,
    }))
}

impl Upgrade {
    fn action(&self) -> String {
        if self.current == self.target {
            format!("Restore the Chromler {} image", self.target)
        } else {
            format!(
                "Update {} from {} to {}",
                self.component, self.current, self.target
            )
        }
    }

    fn confirm(&self) -> Result<bool> {
        let mut stderr = io::stderr().lock();
        write!(stderr, "{} and restart services? [y/N] ", self.action())
            .and_then(|()| stderr.flush())
            .map_err(|error| Error::io("Write update prompt", error))?;
        let mut answer = String::new();
        if io::stdin()
            .read_line(&mut answer)
            .map_err(|error| Error::io("Read update answer", error))?
            == 0
        {
            return Err(Error::input(
                "No confirmation received. Use chromler update --yes for unattended updates.",
            ));
        }
        Ok(matches!(
            answer.trim().to_ascii_lowercase().as_str(),
            "y" | "yes"
        ))
    }
}

pub(crate) fn outdated(deployment: &Deployment) -> Result<()> {
    let image = deployment.image()?;
    let bundle = (official(&image) && deployment.is_managed()?)
        .then(|| bundle_version(deployment))
        .transpose()?;
    if let Some(upgrade) = available(deployment, &image, bundle)? {
        println!(
            "{} {} is installed. Latest stable release is {}.",
            upgrade.component, upgrade.current, upgrade.target
        );
        if bundle.is_some() {
            println!(
                "Run chromler update to {}.",
                if upgrade.current == upgrade.target {
                    "restore the image"
                } else {
                    "upgrade"
                }
            );
        }
    }
    Ok(())
}

pub(super) fn select_update(deployment: &Deployment, yes: bool) -> Result<Option<String>> {
    let image = deployment.image()?;
    if !official(&image) {
        return Ok(Some(image));
    }
    let Some(upgrade) = available(deployment, &image, Some(bundle_version(deployment)?))? else {
        return Ok(None);
    };
    if !yes && !upgrade.confirm()? {
        println!("Update cancelled.");
        return Ok(None);
    }
    terminal::progress("Release", &upgrade.action());
    Ok(Some(upgrade.image))
}
