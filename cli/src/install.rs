mod setup;
mod transaction;

use crate::cli::{Group, InstallOptions};
use crate::deployment::{self, Deployment, launcher_name, receipt_path};
use crate::docker;
use crate::error::{Error, Result};
use crate::{files, operations, terminal};
use setup::{credentials, write_configuration};
use std::env;
use std::fs;
use std::io;
use std::path::{Path, PathBuf};

const RELEASE: &str = "ghcr.io/wanted80/chromler";
const LOCAL: &str = "chromler:local";
const BUNDLE: &[&str] = &[
    "compose.yaml",
    "resolv.conf",
    ".env.example",
    "config.example.jsonc",
    "config.schema.json",
];
const RECORDS: &[&str] = &[
    ".env",
    ".chromler-bin",
    ".chromler-source",
    ".chromler-track",
    ".chromler-install",
    ".chromler-executable",
];
const VERIFY: &str = r#"
import { readFileSync } from 'node:fs';
import { parseRuntimeConfig } from '/app/build/runtime-config.js';
try { parseRuntimeConfig(readFileSync(0, 'utf8')); }
catch (error) { console.error(error.message); process.exitCode = 1; }
"#;

pub(crate) fn install(deployment: &Deployment, options: InstallOptions) -> Result<()> {
    install_selected(deployment, options, false)
}

fn install_selected(deployment: &Deployment, options: InstallOptions, update: bool) -> Result<()> {
    let path = &deployment.path;
    let bin = match options.bin_dir.clone() {
        Some(bin) => bin,
        None if marker(path)? => recorded_bin(path)?,
        None => deployment::home()?.join(".local/bin"),
    };
    let parent = path
        .parent()
        .ok_or_else(|| Error::input("Select a deployment directory with a parent."))?;
    fs::create_dir_all(parent).map_err(|error| Error::io("Prepare installation parent", error))?;
    let _lock = deployment.lock()?;
    let existing = preflight(path)?;
    if update && !existing {
        return Err(Error::input("Run chromler install first."));
    }
    let bin = canonical_directory(&bin)?;
    if bin == *path || bin.starts_with(path) {
        return Err(Error::input(
            "The executable directory must be outside the deployment directory.",
        ));
    }
    if existing && path.join("compose.yaml").is_file() {
        deployment.check_project_owner(if update {
            deployment::Ownership::Reserve
        } else {
            deployment::Ownership::Check
        })?;
    }
    let launcher = bin.join(launcher_name());
    check_launcher(path, &launcher)?;
    let credentials = if existing {
        None
    } else {
        Some(credentials(&options)?)
    };
    let source = options
        .build
        .as_ref()
        .map(|directory| {
            let directory = directory
                .canonicalize()
                .map_err(|error| Error::io("Locate source checkout", error))?;
            if !directory.join("Dockerfile").is_file() {
                return Err(Error::input("The selected checkout has no Dockerfile."));
            }
            Ok(directory)
        })
        .transpose()?;

    terminal::progress("Image", "Preparing the Chromler release");
    let track = source.is_none() && options.image.is_none();
    let image = select_image(source.as_deref(), options.image.as_deref(), update)?;
    let stage =
        tempfile::tempdir_in(parent).map_err(|error| Error::io("Stage deployment", error))?;
    let bundle = stage.path().join("bundle");
    get_bundle(&image, &bundle)?;
    let payload = stage.path().join("deployment");
    fs::create_dir(&payload).map_err(|error| Error::io("Stage deployment files", error))?;
    for name in BUNDLE {
        files::copy(&bundle.join(name), &payload.join(name), 0o644)?;
    }
    files::copy(
        &bundle.join("chromler"),
        &payload.join(".chromler-executable"),
        0o700,
    )?;

    terminal::progress("Config", "Validating settings offline");
    let env = if let Some(credentials) = credentials {
        write_configuration(&image, &payload, &credentials)?;
        let env = read(&payload.join(".env.example"), "Read bootstrap settings")?;
        if credentials.http.is_some() {
            replace_setting(
                &env,
                "HTTP_WIREGUARD_CONFIG",
                "./secrets/http-wireguard.conf",
            )?
        } else {
            env
        }
    } else {
        let config_path = if path.join("compose.yaml").is_file() {
            deployment.config_path()?
        } else {
            deployment.config_path_for(&payload.join("compose.yaml"))?
        };
        let config = fs::read(config_path)
            .map_err(|error| Error::io("Read existing configuration", error))?;
        let mut command = docker::offline_node(&image, true);
        command.args(["--input-type=module", "-e", VERIFY]);
        docker::exchange(command, "Validate existing configuration", &config)?;
        read(&path.join(".env"), "Read deployment settings")?
    };
    let env = replace_setting(&env, "CHROMLER_IMAGE", &image)?;
    files::write(&payload.join(".env"), env.as_bytes(), 0o600)?;
    files::write(
        &payload.join(".chromler-bin"),
        path_text(&bin)?.as_bytes(),
        0o600,
    )?;
    files::write(
        &payload.join(".chromler-source"),
        source
            .as_deref()
            .map(path_text)
            .transpose()?
            .unwrap_or("")
            .as_bytes(),
        0o600,
    )?;
    files::write(
        &payload.join(".chromler-track"),
        if track { b"latest" } else { b"" },
        0o600,
    )?;
    files::write(&payload.join(".chromler-install"), b"chromler\n", 0o600)?;

    let staged = Deployment {
        path: payload.clone(),
    };
    let dependencies = staged.capture(&["config", "--images", "vpn"])?;
    if dependencies.trim().is_empty() {
        return Err(Error::docker(
            "Cannot resolve VPN images from the Compose bundle.",
        ));
    }
    for dependency in dependencies.lines().filter(|line| !line.trim().is_empty()) {
        prepare_image(dependency, false)?;
    }

    terminal::progress("Install", "Saving the deployment and launcher");
    transaction::commit(stage, &payload, path, &launcher, existing)?;
    if update {
        deployment.check_project_owner(deployment::Ownership::Reserve)?;
        operations::apply(deployment, Group::All)
    } else {
        println!("Installed to {}.", path.display());
        println!(
            "Run {} start, then {} dashboard.",
            launcher.display(),
            launcher.display()
        );
        Ok(())
    }
}

pub(crate) fn update(deployment: &Deployment, image: Option<String>) -> Result<()> {
    if !marker(&deployment.path)? {
        return Err(Error::input("Run chromler install first."));
    }
    let mut options = InstallOptions {
        image,
        non_interactive: true,
        ..InstallOptions::default()
    };
    if options.image.is_none() {
        let source = optional_read(&deployment.path.join(".chromler-source"))?;
        let track = optional_read(&deployment.path.join(".chromler-track"))?;
        if !source.trim().is_empty() {
            options.build = Some(source.trim_end_matches('\n').into());
        } else if track.trim() != "latest" {
            options.image = Some(deployment.image()?);
        }
    }
    install_selected(deployment, options, true)
}

pub(crate) fn uninstall(deployment: &Deployment) -> Result<()> {
    let _lock = deployment.lock()?;
    let path = &deployment.path;
    if !marker(path)? {
        return Err(Error::input(
            "Uninstall requires a managed Chromler deployment.",
        ));
    }
    let launcher = recorded_bin(path)?.join(launcher_name());
    check_launcher(path, &launcher)?;
    if path.join("compose.yaml").is_file()
        || launcher.exists()
        || path.join(".chromler-executable").exists()
    {
        deployment.require_files()?;
        deployment.check_project_owner(deployment::Ownership::Preserve)?;
        deployment.compose(&["down", "--remove-orphans"])?;
    }
    for name in BUNDLE.iter().copied().chain([".chromler-executable"]) {
        files::remove(&path.join(name))?;
    }
    if receipt_matches(path, &launcher)? {
        files::remove(&receipt_path(&launcher))?;
    }
    files::remove(&launcher)?;
    println!(
        "Uninstalled. Configuration and credentials remain in {}. Docker volumes were kept.",
        path.display()
    );
    Ok(())
}

fn preflight(path: &Path) -> Result<bool> {
    match fs::symlink_metadata(path) {
        Ok(metadata) if !metadata.is_dir() => {
            return Err(Error::input(
                "The deployment path must be a directory, without a symlink.",
            ));
        }
        Ok(_) => {}
        Err(error) if error.kind() == io::ErrorKind::NotFound => return Ok(false),
        Err(error) => return Err(Error::io("Inspect deployment", error)),
    }
    let existing = marker(path)?;
    if !existing
        && fs::read_dir(path)
            .map_err(|error| Error::io("Inspect deployment", error))?
            .next()
            .is_some()
    {
        return Err(Error::input(
            "Choose an empty directory or a managed Chromler deployment.",
        ));
    }
    for name in BUNDLE
        .iter()
        .chain(RECORDS)
        .copied()
        .chain(["config.jsonc"])
    {
        files::regular(&path.join(name))?;
    }
    Ok(existing)
}

fn canonical_directory(path: &Path) -> Result<PathBuf> {
    if path.is_symlink() {
        return Err(Error::input(
            "The executable directory must not be a symlink.",
        ));
    }
    fs::create_dir_all(path).map_err(|error| Error::io("Prepare executable directory", error))?;
    path.canonicalize()
        .map_err(|error| Error::io("Resolve executable directory", error))
}

fn recorded_bin(path: &Path) -> Result<PathBuf> {
    let text = optional_read(&path.join(".chromler-bin"))?;
    let bin = PathBuf::from(text.trim_end_matches('\n'));
    if !bin.is_absolute() || bin.is_symlink() {
        return Err(Error::config("Invalid managed launcher directory."));
    }
    Ok(bin)
}

fn marker(path: &Path) -> Result<bool> {
    let record = path.join(".chromler-install");
    if files::regular(&record)?.is_none() {
        return Ok(false);
    }
    if read(&record, "Read installation marker")?.trim_end() != "chromler" {
        return Err(Error::config("Invalid Chromler installation marker."));
    }
    Ok(true)
}

fn check_launcher(path: &Path, launcher: &Path) -> Result<()> {
    let record = files::regular(&receipt_path(launcher))?;
    if record.is_some() && !receipt_matches(path, launcher)? {
        return Err(Error::input(
            "The launcher is reserved for another deployment.",
        ));
    }
    let Some(metadata) = files::regular(launcher)? else {
        return Ok(());
    };
    let running =
        env::current_exe().map_err(|error| Error::io("Locate running executable", error))?;
    if running == launcher && record.is_none() {
        return Ok(());
    }
    if metadata.len() > 64 * 1024 * 1024 {
        return Err(Error::input(
            "The existing launcher is too large to be a managed Chromler executable.",
        ));
    }
    let bytes = fs::read(launcher).map_err(|error| Error::io("Read launcher", error))?;
    let known = path.join(".chromler-executable");
    if receipt_matches(path, launcher)?
        && files::regular(&known)?.is_some()
        && fs::read(known).map_err(|error| Error::io("Check launcher ownership", error))? == bytes
    {
        return Ok(());
    }
    Err(Error::input(
        "The launcher belongs to another installation or program. Select another --bin-dir.",
    ))
}

fn receipt_matches(path: &Path, launcher: &Path) -> Result<bool> {
    let record = receipt_path(launcher);
    Ok(optional_read(&record)?.trim_end_matches('\n') == path_text(path)?)
}

fn select_image(source: Option<&Path>, image: Option<&str>, update: bool) -> Result<String> {
    if let Some(source) = source {
        let mut command = docker::command();
        command.args(["build", "--tag", LOCAL]).arg(source);
        docker::run(command, "Build Chromler image")?;
        return Ok(LOCAL.to_owned());
    }
    if let Some(image) = image {
        prepare_image(image, update && image != LOCAL)?;
        return Ok(image.to_owned());
    }
    let latest = format!("{RELEASE}:latest");
    prepare_image(&latest, true)?;
    let mut command = docker::command();
    command.args([
        "image",
        "inspect",
        "--format",
        "{{range .RepoDigests}}{{println .}}{{end}}",
        &latest,
    ]);
    let digests = docker::capture(command, "Read release digest")?;
    let prefix = format!("{RELEASE}@sha256:");
    digests
        .lines()
        .find(|line| {
            line.strip_prefix(&prefix).is_some_and(|hash| {
                hash.len() == 64
                    && hash
                        .bytes()
                        .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
            })
        })
        .map(str::to_owned)
        .ok_or_else(|| Error::docker("Cannot pin the public Chromler image digest."))
}

fn prepare_image(image: &str, pull: bool) -> Result<()> {
    if !valid_image(image) {
        return Err(Error::input("Invalid Docker image reference."));
    }
    if !pull {
        let status = docker::command()
            .args(["image", "inspect", image])
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .status()
            .map_err(|error| Error::io("Inspect Docker image", error))?;
        if status.success() {
            return Ok(());
        }
        if image == LOCAL {
            return Err(Error::docker(
                "Build chromler:local with --build CHECKOUT first.",
            ));
        }
    }
    let mut command = docker::command();
    command.args(["pull", image]);
    docker::run(command, "Pull Docker image")
}

fn valid_image(image: &str) -> bool {
    image
        .as_bytes()
        .first()
        .is_some_and(u8::is_ascii_alphanumeric)
        && image
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || b"._/:@-".contains(&byte))
}

fn get_bundle(image: &str, bundle: &Path) -> Result<()> {
    fs::create_dir(bundle).map_err(|error| Error::io("Prepare image bundle", error))?;
    let mut command = docker::command();
    command.args([
        "create",
        "--pull",
        "never",
        "--network",
        "none",
        "--entrypoint",
        "/bin/true",
        image,
    ]);
    let id = docker::capture(command, "Open image bundle")?;
    let id = id.trim();
    if id.len() != 64 || !id.bytes().all(|byte| byte.is_ascii_hexdigit()) {
        return Err(Error::docker(
            "Docker returned an invalid container identifier.",
        ));
    }
    let mut command = docker::command();
    command
        .arg("cp")
        .arg(format!("{id}:/app/installation/."))
        .arg(bundle);
    let extraction = docker::run(command, "Extract deployment bundle");
    let mut command = docker::command();
    command.args(["rm", id]);
    let cleanup = docker::capture(command, "Remove extraction container");
    extraction?;
    cleanup?;
    Ok(())
}

fn optional_read(path: &Path) -> Result<String> {
    files::regular(path)?.map_or_else(
        || Ok(String::new()),
        |_| read(path, "Read installation metadata"),
    )
}

fn read(path: &Path, action: &str) -> Result<String> {
    fs::read_to_string(path).map_err(|error| Error::io(action, error))
}

fn path_text(path: &Path) -> Result<&str> {
    path.to_str()
        .filter(|value| !value.contains(['\n', '\r']))
        .ok_or_else(|| Error::input("Use a UTF-8 path without line breaks."))
}

fn replace_setting(source: &str, key: &str, value: &str) -> Result<String> {
    let prefix = format!("{key}=");
    let mut matches = 0;
    let mut output = String::new();
    for line in source.lines() {
        if line.starts_with(&prefix) {
            matches += 1;
            output.push_str(&prefix);
            output.push_str(value);
        } else {
            output.push_str(line);
        }
        output.push('\n');
    }
    if matches == 1 {
        Ok(output)
    } else {
        Err(Error::config(format!(
            "Expected one {key} setting in .env."
        )))
    }
}
