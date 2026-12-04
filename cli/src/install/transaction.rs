use super::{BUNDLE, RECORDS, path_text};
use crate::deployment::receipt_path;
use crate::error::{Error, Result};
use crate::files;
use std::fs;
use std::path::{Path, PathBuf};

struct Replacement {
    source: PathBuf,
    target: PathBuf,
    mode: u32,
    backup: Option<(PathBuf, u32)>,
}

pub(super) fn commit(
    stage: tempfile::TempDir,
    payload: &Path,
    path: &Path,
    launcher: &Path,
    existing: bool,
) -> Result<()> {
    let record = stage.path().join("launcher-record");
    files::write(&record, path_text(path)?.as_bytes(), 0o600)?;
    let mut changes = Vec::new();
    if existing {
        for name in BUNDLE.iter().chain(RECORDS) {
            changes.push(replacement(
                payload.join(name),
                path.join(name),
                stage.path(),
                changes.len(),
            )?);
        }
    }
    changes.push(replacement(
        record,
        receipt_path(launcher),
        stage.path(),
        changes.len(),
    )?);
    let executable = if existing { payload } else { path }.join(".chromler-executable");
    changes.push(replacement(
        executable,
        launcher.to_path_buf(),
        stage.path(),
        changes.len(),
    )?);
    if let Some(last) = changes.last_mut() {
        last.mode = 0o755;
    }

    let empty_directory = !existing && path.is_dir();
    if !existing {
        fs::rename(payload, path).map_err(|error| Error::io("Publish deployment", error))?;
    }
    for (index, change) in changes.iter().enumerate() {
        if let Err(error) = files::copy(&change.source, &change.target, change.mode) {
            if let Err(restore_error) =
                restore(&changes[..index], path, payload, existing, empty_directory)
            {
                let saved = stage.keep();
                return Err(Error::config(format!(
                    "{error} Could not restore all files ({restore_error}). Backup kept in {}.",
                    saved.display()
                )));
            }
            return Err(error);
        }
    }
    Ok(())
}

fn replacement(
    source: PathBuf,
    target: PathBuf,
    stage: &Path,
    index: usize,
) -> Result<Replacement> {
    let backup = if let Some(metadata) = files::regular(&target)? {
        let copy = stage.join(format!("previous-{index}"));
        files::copy(&target, &copy, 0o600)?;
        Some((copy, files::mode(&metadata)))
    } else {
        None
    };
    // A fresh launcher's source becomes available when the staged directory is published.
    let mode = files::regular(&source)?.as_ref().map_or(0o600, files::mode);
    Ok(Replacement {
        source,
        target,
        mode,
        backup,
    })
}

fn restore(
    changes: &[Replacement],
    path: &Path,
    payload: &Path,
    existing: bool,
    empty_directory: bool,
) -> Result<()> {
    let mut failure = None;
    for change in changes.iter().rev() {
        let result = if let Some((backup, mode)) = &change.backup {
            files::copy(backup, &change.target, *mode)
        } else {
            files::remove(&change.target)
        };
        if let Err(error) = result {
            failure = Some(error);
        }
    }
    if !existing {
        fs::rename(path, payload)
            .map_err(|error| Error::io("Restore deployment directory", error))?;
        if empty_directory {
            fs::create_dir(path)
                .map_err(|error| Error::io("Restore empty deployment directory", error))?;
        }
    }
    failure.map_or(Ok(()), Err)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn failed_replacement_restores_the_installed_bundle() -> Result<()> {
        let root = tempfile::tempdir().map_err(|error| Error::io("Create fixture", error))?;
        let path = root.path().join("deployment");
        let stage =
            tempfile::tempdir_in(root.path()).map_err(|error| Error::io("Stage fixture", error))?;
        let payload = stage.path().join("payload");
        for directory in [&path, &payload] {
            fs::create_dir(directory).map_err(|error| Error::io("Create directory", error))?;
        }
        let launcher = root.path().join("chromler");
        for name in BUNDLE.iter().chain(RECORDS) {
            files::write(&path.join(name), b"previous", 0o600)?;
            if *name != ".chromler-executable" {
                files::write(&payload.join(name), b"replacement", 0o600)?;
            }
        }
        files::write(&launcher, b"previous", 0o755)?;
        assert!(commit(stage, &payload, &path, &launcher, true).is_err());
        for name in BUNDLE.iter().chain(RECORDS) {
            let contents =
                fs::read(path.join(name)).map_err(|error| Error::io("Read fixture", error))?;
            assert_eq!(contents, b"previous");
        }
        assert!(!receipt_path(&launcher).exists());
        Ok(())
    }
}
