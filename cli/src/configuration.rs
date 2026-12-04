use crate::cli::ConfigCommand;
use crate::deployment::Deployment;
use crate::docker;
use crate::error::{Error, Result};
use crate::files;
use serde_json::{Value, json};
use std::env;
use std::fs;
use std::io::{self, Write};
use std::path::Path;
use std::process::Command;

const EXAMPLE: &str = include_str!("../../config.example.jsonc");
const SCHEMA: &str = include_str!("../../config.schema.json");

const EDITOR: &str = r#"
import { readFileSync } from 'node:fs';
import { applyEdits, modify } from 'jsonc-parser';
import { parseRuntimeConfig } from '/app/build/runtime-config.js';
try {
  const { action, source, path, value } = JSON.parse(readFileSync(0, 'utf8'));
  if (action === 'get') {
    const current = path.reduce((entry, key) => entry?.[key], parseRuntimeConfig(source));
    if (current === undefined) throw new Error('Value is not set');
    process.stdout.write(JSON.stringify(current, null, 2) + '\n');
  } else {
    const eol = source.includes('\r\n') ? '\r\n' : '\n';
    const indent = source.match(/^[ \t]+(?="[^"]+"\s*:)/m)?.[0] ?? '  ';
    const edits = modify(source, path, action === 'set' ? value : undefined, {
      formattingOptions: { insertSpaces: !indent.startsWith('\t'), tabSize: indent.length, eol }
    });
    const updated = applyEdits(source, edits);
    parseRuntimeConfig(updated);
    process.stdout.write(updated);
  }
} catch (error) {
  console.error(error instanceof Error ? error.message : 'Invalid configuration');
  process.exitCode = 1;
}
"#;

pub(crate) fn reference(deployment: Option<&Path>, command: ConfigCommand) -> Result<()> {
    match command {
        ConfigCommand::Example => {
            emit(read_reference(deployment, "config.example.jsonc", EXAMPLE)?.as_bytes())
        }
        ConfigCommand::List => {
            let schema = schema(deployment)?;
            let mut out = io::stdout().lock();
            list_keys(&schema, "", &mut out)
                .map_err(|error| Error::io("List configuration keys", error))
        }
        ConfigCommand::Describe { key } => {
            let schema = schema(deployment)?;
            let entry = field(&schema, &key)?;
            emit(format!("{entry:#}\n").as_bytes())
        }
        _ => Err(Error::input("Expected a configuration reference command.")),
    }
}

fn read_reference(deployment: Option<&Path>, name: &str, fallback: &str) -> Result<String> {
    if let Some(path) = deployment {
        match fs::read_to_string(path.join(name)) {
            Ok(text) => return Ok(text),
            Err(error) if error.kind() == io::ErrorKind::NotFound => {}
            Err(error) => return Err(Error::io("Read configuration reference", error)),
        }
    }
    Ok(fallback.to_owned())
}

fn schema(deployment: Option<&Path>) -> Result<Value> {
    let source = read_reference(deployment, "config.schema.json", SCHEMA)?;
    serde_json::from_str(&source).map_err(|_| Error::config("Invalid configuration schema."))
}

fn list_keys(schema: &Value, parent: &str, out: &mut impl Write) -> io::Result<()> {
    if let Some(properties) = schema["properties"].as_object() {
        for (key, entry) in properties {
            let path = if parent.is_empty() {
                key.clone()
            } else {
                format!("{parent}.{key}")
            };
            let description = entry["description"].as_str().unwrap_or_default();
            writeln!(out, "{path}\t{description}")?;
            list_keys(entry, &path, out)?;
        }
    }
    Ok(())
}

fn field<'a>(schema: &'a Value, path: &str) -> Result<&'a Value> {
    path.split('.').try_fold(schema, |entry, key| {
        entry["properties"]
            .get(key)
            .ok_or_else(|| Error::input(format!("Unknown configuration key: {path}")))
    })
}

pub(crate) fn configure(deployment: &Deployment, command: Option<ConfigCommand>) -> Result<()> {
    let config = deployment.config_path()?;
    match command {
        None => emit(format!("{}\n", config.display()).as_bytes()),
        Some(ConfigCommand::Show { effective: false }) => {
            emit(&fs::read(config).map_err(|error| Error::io("Read configuration", error))?)
        }
        Some(ConfigCommand::Show { effective: true }) => read_effective(deployment, &config, None),
        Some(ConfigCommand::Edit) => edit(&config),
        Some(ConfigCommand::Get { key }) => read_effective(deployment, &config, Some(&key)),
        Some(ConfigCommand::Set { key, value }) => {
            let value = serde_json::from_str(&value).unwrap_or(Value::String(value));
            change(deployment, &config, "set", &key, value)
        }
        Some(ConfigCommand::Unset { key }) => {
            change(deployment, &config, "unset", &key, Value::Null)
        }
        Some(command) => reference(Some(&deployment.path), command),
    }
}

fn edit(config: &Path) -> Result<()> {
    let editor = env::var_os("VISUAL")
        .or_else(|| env::var_os("EDITOR"))
        .unwrap_or_else(|| "vi".into());
    let mut command = Command::new(editor);
    command.arg(config);
    docker::run(command, "Configuration editor")?;
    println!(
        "Saved {}. Run chromler validate before applying manual edits.",
        config.display()
    );
    Ok(())
}

fn change(
    deployment: &Deployment,
    config: &Path,
    action: &str,
    key: &str,
    value: Value,
) -> Result<()> {
    field(&schema(Some(&deployment.path))?, key)?;
    let _lock = deployment.lock()?;
    let (metadata, source) = read_for_validation(config)?;
    let path: Vec<_> = key.split('.').collect();
    let result = run_editor(
        deployment,
        &json!({ "action": action, "source": source, "path": path, "value": value }),
    )?;
    if result.len() > 262_144 {
        return Err(Error::config(
            "The edited configuration would exceed 256 KiB.",
        ));
    }
    if result != source {
        files::write(config, result.as_bytes(), files::mode(&metadata))?;
    }
    println!("Saved {key}. Run chromler apply to activate the change.");
    Ok(())
}

fn read_effective(deployment: &Deployment, config: &Path, key: Option<&str>) -> Result<()> {
    if let Some(key) = key {
        field(&schema(Some(&deployment.path))?, key)?;
    }
    let _lock = deployment.lock()?;
    let (_, source) = read_for_validation(config)?;
    let path: Vec<_> = key.into_iter().flat_map(|key| key.split('.')).collect();
    let result = run_editor(
        deployment,
        &json!({ "action": "get", "source": source, "path": path }),
    )?;
    emit(result.as_bytes())
}

pub(crate) fn read_for_validation(config: &Path) -> Result<(fs::Metadata, String)> {
    let metadata =
        files::regular(config)?.ok_or_else(|| Error::config("Configuration file is missing."))?;
    if metadata.len() > 262_144 {
        return Err(Error::config("Configuration file exceeds 256 KiB."));
    }
    let source =
        fs::read_to_string(config).map_err(|error| Error::io("Read configuration", error))?;
    Ok((metadata, source))
}

fn run_editor(deployment: &Deployment, request: &Value) -> Result<String> {
    let image = deployment.image()?;
    let mut command = docker::offline_node(&image, true);
    command.args(["--input-type=module", "-e", EDITOR]);
    docker::exchange(
        command,
        "Validate configuration",
        request.to_string().as_bytes(),
    )
}

fn emit(content: &[u8]) -> Result<()> {
    io::stdout()
        .lock()
        .write_all(content)
        .map_err(|error| Error::io("Write output", error))
}
