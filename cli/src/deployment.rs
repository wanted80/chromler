use crate::docker;
use crate::error::{Error, Result};
use std::env;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;

pub(crate) struct Deployment {
    pub(crate) path: PathBuf,
}

pub(crate) enum Ownership {
    Check,
    Reserve,
    Preserve,
}

const OWNER_DIRECTORY: &str = "io.chromler.owner.directory";
const OWNER_PROJECT: &str = "io.chromler.owner.project";

impl Deployment {
    pub(crate) fn new(path: Option<PathBuf>, installing: bool) -> Result<Self> {
        let path = match path {
            Some(path) => path,
            None => {
                let current = env::current_dir()
                    .map_err(|error| Error::io("Read working directory", error))?;
                if let Some(path) = installed_directory()? {
                    path
                } else if !installing
                    && current.join(".env").is_file()
                    && current.join("compose.yaml").is_file()
                {
                    current
                } else {
                    default_directory()?
                }
            }
        };
        let path = std::path::absolute(path)
            .map_err(|error| Error::io("Resolve deployment path", error))?;
        Ok(Self { path })
    }

    pub(crate) fn require_files(&self) -> Result<()> {
        if self.path.join("compose.yaml").is_file() && self.path.join(".env").is_file() {
            Ok(())
        } else {
            Err(Error::input(format!(
                "Missing compose.yaml or .env in {}. Run chromler install, or select a deployment with --dir.",
                self.path.display()
            )))
        }
    }

    pub(crate) fn is_managed(&self) -> Result<bool> {
        let record = self.path.join(".chromler-install");
        if crate::files::regular(&record)?.is_none() {
            return Ok(false);
        }
        let marker = fs::read_to_string(record)
            .map_err(|error| Error::io("Read installation marker", error))?;
        if marker.trim_end() != "chromler" {
            return Err(Error::config("Invalid Chromler installation marker."));
        }
        Ok(true)
    }

    pub(crate) fn lock(&self) -> Result<fs::File> {
        let parent = self
            .path
            .parent()
            .ok_or_else(|| Error::input("Deployment directory has no parent."))?;
        let name = self
            .path
            .file_name()
            .ok_or_else(|| Error::input("Deployment directory has no name."))?;
        let mut filename = std::ffi::OsString::from(".");
        filename.push(name);
        filename.push(".chromler.lock");
        let lock_path = parent.join(filename);
        crate::files::regular(&lock_path)?;
        let mut options = fs::OpenOptions::new();
        options.read(true).write(true).create(true).truncate(false);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            options.mode(0o600);
        }
        let lock = options
            .open(lock_path)
            .map_err(|error| Error::io("Open deployment lock", error))?;
        lock.try_lock()
            .map_err(|error| Error::input(format!("Cannot lock the deployment. {error}")))?;
        Ok(lock)
    }

    pub(crate) fn compose_command(&self) -> Result<Command> {
        self.compose_file_command(&self.path.join("compose.yaml"))
    }

    fn compose_file_command(&self, compose: &Path) -> Result<Command> {
        let mut command = docker::command();
        if self.is_managed()? {
            command.env_remove("CHROMLER_IMAGE");
        }
        command
            .env_remove("COMPOSE_PROJECT_NAME")
            .env(
                "CHROMLER_DEPLOYMENT_DIR",
                self.path
                    .canonicalize()
                    .unwrap_or_else(|_| self.path.clone()),
            )
            .arg("compose")
            .arg("--project-directory")
            .arg(&self.path)
            .arg("--env-file")
            .arg(self.path.join(".env"))
            .arg("-f")
            .arg(compose)
            .args(["--profile", "http"]);
        Ok(command)
    }

    pub(crate) fn compose(&self, args: &[&str]) -> Result<()> {
        let mut command = self.compose_command()?;
        command.args(args);
        docker::run(command, "Docker Compose")
    }

    pub(crate) fn capture(&self, args: &[&str]) -> Result<String> {
        let mut command = self.compose_command()?;
        command.args(args);
        docker::capture(command, "Docker Compose")
    }

    /// Detect old shell-selected stacks and collisions with another installation before mutation.
    pub(crate) fn check_project_owner(&self, ownership: Ownership) -> Result<()> {
        let config = self.compose_config()?;
        let name = config["name"]
            .as_str()
            .ok_or_else(|| Error::config("Missing Compose project name."))?;
        let directory = self
            .path
            .canonicalize()
            .map_err(|error| Error::io("Resolve deployment", error))?;
        let directory_text = directory
            .to_str()
            .ok_or_else(|| Error::config("The deployment directory must be valid UTF-8."))?;
        let directory_label = "com.docker.compose.project.working_dir";
        let project_label = "com.docker.compose.project";
        let mut has_container = false;
        for (filter, label, expected) in [
            (
                format!("label={project_label}={name}"),
                directory_label,
                directory.as_os_str(),
            ),
            (
                format!("label={directory_label}={}", directory.display()),
                project_label,
                std::ffi::OsStr::new(name),
            ),
        ] {
            let mut query = docker::command();
            query.args([
                "ps",
                "--all",
                "--filter",
                &filter,
                "--format",
                &format!("{{{{.Label \"{label}\"}}}}"),
            ]);
            let owners = docker::capture(query, "Check deployment ownership")?;
            has_container |= !owners.is_empty();
            if owners
                .lines()
                .any(|owner| std::ffi::OsStr::new(owner) != expected)
            {
                return Err(Error::config(
                    "Existing Compose containers belong to a different project or deployment directory. Check COMPOSE_PROJECT_NAME in the deployment .env.",
                ));
            }
        }
        let projects = owner_labels(OWNER_DIRECTORY, directory_text, OWNER_PROJECT)?;
        let owners = owner_labels(OWNER_PROJECT, name, OWNER_DIRECTORY)?;
        if projects.lines().any(|project| project != name)
            || owners.lines().any(|owner| owner != directory_text)
        {
            return Err(Error::config(
                "Retained Docker state belongs to a different project or deployment directory. Check COMPOSE_PROJECT_NAME in the deployment .env.",
            ));
        }
        if !owners.is_empty() || matches!(ownership, Ownership::Check) {
            return Ok(());
        }
        let mut list = docker::command();
        list.args([
            "volume",
            "ls",
            "--quiet",
            "--filter",
            &format!("label={project_label}={name}"),
        ]);
        let has_volumes = !docker::capture(list, "Check retained Compose volumes")?.is_empty();
        if has_volumes && !has_container {
            return Err(Error::config(
                "Retained Compose volumes have no recorded owner. Verify their project and original directory before managing this deployment.",
            ));
        }
        if !has_volumes && matches!(ownership, Ownership::Preserve) {
            return Ok(());
        }
        // A named volume's initial labels survive both concurrent create calls and Compose down.
        let mut claim = docker::command();
        claim.args([
            "volume",
            "create",
            "--label",
            &format!("{OWNER_PROJECT}={name}"),
            "--label",
            &format!("{OWNER_DIRECTORY}={directory_text}"),
            &format!("chromler-owner-{name}"),
        ]);
        docker::capture(claim, "Record deployment ownership")?;
        let owners = owner_labels(OWNER_PROJECT, name, OWNER_DIRECTORY)?;
        if owners.lines().next() != Some(directory_text)
            || owners.lines().any(|owner| owner != directory_text)
        {
            return Err(Error::config(
                "Could not reserve Docker state for this deployment directory.",
            ));
        }
        Ok(())
    }

    pub(crate) fn image(&self) -> Result<String> {
        let config = self.compose_config()?;
        Self::runtime_image(&config)
    }

    pub(crate) fn configuration_input(&self) -> Result<(String, PathBuf)> {
        let config = self.compose_config()?;
        Ok((
            Self::runtime_image(&config)?,
            self.worker_config_path(&config)?,
        ))
    }

    fn runtime_image(config: &serde_json::Value) -> Result<String> {
        config
            .pointer("/services/vpn-config/image")
            .and_then(serde_json::Value::as_str)
            .map(str::to_owned)
            .ok_or_else(|| Error::config("The vpn-config service has no image."))
    }

    pub(crate) fn config_path(&self) -> Result<PathBuf> {
        let config = self.compose_config()?;
        self.worker_config_path(&config)
    }

    pub(crate) fn config_path_for(&self, compose: &Path) -> Result<PathBuf> {
        let mut command = self.compose_file_command(compose)?;
        command.args(["config", "--format", "json"]);
        let json = docker::capture(command, "Resolve preserved configuration")?;
        let config = serde_json::from_str(&json)
            .map_err(|_| Error::docker("Docker Compose returned invalid configuration JSON."))?;
        self.worker_config_path(&config)
    }

    fn worker_config_path(&self, config: &serde_json::Value) -> Result<PathBuf> {
        let source = config
            .pointer("/services/worker/volumes")
            .and_then(serde_json::Value::as_array)
            .and_then(|volumes| {
                volumes.iter().find(|volume| {
                    volume["type"] == "bind" && volume["target"] == "/app/config.jsonc"
                })
            })
            .and_then(|volume| volume["source"].as_str())
            .ok_or_else(|| Error::config("The worker has no configuration file bind mount."))?;
        Ok(self.path.join(source))
    }

    fn compose_config(&self) -> Result<serde_json::Value> {
        self.require_files()?;
        let json = self.capture(&["config", "--format", "json"])?;
        serde_json::from_str(&json)
            .map_err(|_| Error::docker("Docker Compose returned invalid configuration JSON."))
    }
}

fn owner_labels(filter: &str, value: &str, label: &str) -> Result<String> {
    let mut query = docker::command();
    query.args([
        "volume",
        "ls",
        "--filter",
        &format!("label={filter}={value}"),
        "--format",
        &format!("{{{{.Label \"{label}\"}}}}"),
    ]);
    docker::capture(query, "Check retained deployment ownership")
}

pub(crate) fn default_directory() -> Result<PathBuf> {
    if let Some(path) = env::var_os("XDG_DATA_HOME")
        .map(PathBuf::from)
        .filter(|path| path.is_absolute())
    {
        Ok(path.join("chromler"))
    } else {
        Ok(home()?.join(".local/share/chromler"))
    }
}

pub(crate) fn home() -> Result<PathBuf> {
    env::home_dir().ok_or_else(|| {
        Error::input("Cannot find your home directory. Specify --dir and --bin-dir.")
    })
}

pub(crate) fn launcher_name() -> &'static str {
    if cfg!(windows) {
        "chromler.exe"
    } else {
        "chromler"
    }
}

pub(crate) fn receipt_path(binary: &Path) -> PathBuf {
    binary.with_file_name(".chromler-deployment")
}

fn installed_directory() -> Result<Option<PathBuf>> {
    let binary = env::current_exe().map_err(|error| Error::io("Locate Chromler", error))?;
    match fs::read_to_string(receipt_path(&binary)) {
        Ok(text) => {
            let path = PathBuf::from(text.trim_end_matches('\n'));
            if !path.is_absolute() {
                return Err(Error::config(
                    "Invalid Chromler deployment record. Use --dir to select a deployment.",
                ));
            }
            Ok(Some(path))
        }
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(error) => Err(Error::io("Read Chromler deployment record", error)),
    }
}
