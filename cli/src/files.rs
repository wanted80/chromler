use crate::error::{Error, Result};
use std::fs::{self, File, Metadata};
use std::io::{self, Write};
use std::path::Path;

pub(crate) fn regular(path: &Path) -> Result<Option<Metadata>> {
    match fs::symlink_metadata(path) {
        Ok(metadata) if metadata.is_file() => Ok(Some(metadata)),
        Ok(_) => Err(Error::input(format!(
            "Expected a regular file at {}.",
            path.display()
        ))),
        Err(error) if error.kind() == io::ErrorKind::NotFound => Ok(None),
        Err(error) => Err(Error::io("Inspect file", error)),
    }
}

#[cfg(unix)]
pub(crate) fn mode(metadata: &Metadata) -> u32 {
    use std::os::unix::fs::PermissionsExt;
    metadata.permissions().mode() & 0o777
}

#[cfg(not(unix))]
pub(crate) fn mode(_: &Metadata) -> u32 {
    0o644
}

pub(crate) fn write(path: &Path, contents: &[u8], mode: u32) -> Result<()> {
    replace(path, mode, |file| file.write_all(contents))
}

pub(crate) fn copy(from: &Path, to: &Path, mode: u32) -> Result<()> {
    if regular(from)?.is_none() {
        return Err(Error::input(format!("Missing file {}.", from.display())));
    }
    let mut source = File::open(from).map_err(|error| Error::io("Open source file", error))?;
    replace(to, mode, |target| io::copy(&mut source, target).map(|_| ()))
}

fn replace(path: &Path, mode: u32, write: impl FnOnce(&mut File) -> io::Result<()>) -> Result<()> {
    regular(path)?;
    let parent = path
        .parent()
        .ok_or_else(|| Error::input("File has no parent directory."))?;
    let mut file =
        tempfile::NamedTempFile::new_in(parent).map_err(|error| Error::io("Stage file", error))?;
    write(file.as_file_mut()).map_err(|error| Error::io("Write staged file", error))?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        file.as_file()
            .set_permissions(fs::Permissions::from_mode(mode))
            .map_err(|error| Error::io("Protect staged file", error))?;
    }
    #[cfg(not(unix))]
    let _ = mode;
    file.as_file()
        .sync_all()
        .map_err(|error| Error::io("Sync staged file", error))?;
    file.persist(path)
        .map_err(|error| Error::io("Replace file", error.error))?;
    Ok(())
}

pub(crate) fn remove(path: &Path) -> Result<()> {
    if regular(path)?.is_some() {
        fs::remove_file(path).map_err(|error| Error::io("Remove managed file", error))?;
    }
    Ok(())
}
