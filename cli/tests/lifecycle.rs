//! Exercise the real CLI and filesystem with a process-local Docker substitute.
#![cfg(unix)]
use std::fs;
use std::io;
use std::os::unix::fs::PermissionsExt;
use std::path::PathBuf;
use std::process::{Command, Output};
use tempfile::TempDir;

struct Fixture {
    root: TempDir,
    deployment: PathBuf,
    bin: PathBuf,
}

impl Fixture {
    fn new() -> io::Result<Self> {
        let root = tempfile::tempdir()?;
        let deployment = root.path().join("deployment");
        let bin = root.path().join("bin");
        let docker = root.path().join("docker");
        fs::write(
            &docker,
            r#"#!/bin/sh
set -eu
case "$1" in
  image|rm|pull) ;;
  ps)
    case "$*" in
      *"--filter label=com.docker.compose.project.working_dir="*)
        if test -f "$FIXTURE/old-name"; then echo old-name; fi ;;
      *"--filter label=com.docker.compose.project=fixture"*)
        if test -f "$FIXTURE/other-directory"; then echo /another-directory;
        elif test -f "$FIXTURE/legacy-container"; then cat "$FIXTURE/legacy-container"; fi ;;
      *) exit 8 ;;
    esac
    ;;
  volume)
    case "$2" in
      ls)
        case "$*" in
          *'label=io.chromler.owner.project=fixture'*)
            if test -f "$FIXTURE/volume-owner"; then cat "$FIXTURE/volume-owner"; fi ;;
          *'label=io.chromler.owner.directory='*)
            if test -f "$FIXTURE/volume-owner" && test "$4" = "label=io.chromler.owner.directory=$(cat "$FIXTURE/volume-owner")"; then echo fixture; fi ;;
          *'label=com.docker.compose.project=fixture'*)
            if test -f "$FIXTURE/legacy-volumes"; then echo fixture_chromler-state; fi ;;
          *) exit 8 ;;
        esac ;;
      create)
        if test ! -f "$FIXTURE/volume-owner"; then
          printf '%s\n' "${6#io.chromler.owner.directory=}" > "$FIXTURE/volume-owner"
        fi
        echo chromler-owner-fixture ;;
      *) exit 8 ;;
    esac ;;
  create) printf '%064d\n' 1 ;;
  cp)
    cp -R "$FIXTURE/bundle/." "$3/"
    ;;
  run)
    case "$*" in
      *'Math.ceil('*)
        case "$*" in
          *'--pull never --network none --read-only'*) cat >"$FIXTURE/service-config" ;;
          *) exit 6 ;;
        esac
        if test -f "$FIXTURE/http-enabled"; then echo 1:120; else echo 0:120; fi
        exit 0 ;;
    esac
    if test -f "$FIXTURE/capture-config"; then
      case "$*" in
        *'--pull never --network none --read-only'*) cat >"$FIXTURE/config-request" ;;
        *) exit 6 ;;
      esac
      cat "$FIXTURE/effective-config"
    else
      cat >/dev/null
      echo '{"version":1}'
    fi
    ;;
  compose)
    test -z "${COMPOSE_PROJECT_NAME:-}" || exit 7
    echo "$*" >>"$FIXTURE/compose-log"
    case "$*" in
      *'config --images vpn') echo fixture-vpn ;;
      *'config --format json') printf '{"name":"fixture","services":{"vpn-config":{"image":"fixture"},"worker":{"volumes":[{"type":"bind","target":"/app/config.jsonc","source":"config.jsonc"}]}}}\n' ;;
      *'Math.ceil('*) exit 7 ;;
      *'ps --status running --quiet worker')
        if test -f "$FIXTURE/worker-running"; then echo worker-container; fi ;;
      *'down --remove-orphans') test ! -f "$FIXTURE/down-fails" ;;
      *"exec -T worker node --input-type=module -e"*) cat >"$FIXTURE/crawl-body" ;;
    esac
    ;;
  *) exit 9 ;;
esac
"#,
        )?;
        fs::set_permissions(&docker, fs::Permissions::from_mode(0o755))?;
        let bundle = root.path().join("bundle");
        fs::create_dir(&bundle)?;
        for name in [
            "compose.yaml",
            "resolv.conf",
            "config.example.jsonc",
            "config.schema.json",
            "chromler",
        ] {
            fs::write(bundle.join(name), name)?;
        }
        fs::write(
            bundle.join(".env.example"),
            "CHROMLER_IMAGE=example\nCOMPOSE_PROJECT_NAME=fixture\nHTTP_WIREGUARD_CONFIG=\n",
        )?;
        fs::write(root.path().join("provider.conf"), "fixture credential")?;
        Ok(Self {
            root,
            deployment,
            bin,
        })
    }

    fn command(&self) -> Command {
        let mut command = Command::new(env!("CARGO_BIN_EXE_chromler"));
        command
            .arg("--dir")
            .arg(&self.deployment)
            .env("FIXTURE", self.root.path())
            .env(
                "PATH",
                format!("{}:/usr/bin:/bin", self.root.path().display()),
            )
            .env("COMPOSE_PROJECT_NAME", "unrelated");
        command
    }

    fn install(&self) -> io::Result<Output> {
        self.command()
            .args([
                "install",
                "--non-interactive",
                "--image",
                "fixture",
                "--bin-dir",
            ])
            .arg(&self.bin)
            .arg("--wireguard")
            .arg(self.root.path().join("provider.conf"))
            .output()
    }
}

fn success(output: &Output) {
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
}

#[test]
fn install_start_update_and_uninstall_preserve_the_managed_identity_and_data() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    let credential = fixture.deployment.join("secrets/wireguard.conf");
    assert_eq!(
        fs::metadata(&credential)?.permissions().mode() & 0o777,
        0o600
    );
    let config = fixture.deployment.join("config.jsonc");
    fs::write(&config, "preserved operator settings")?;
    success(&fixture.command().arg("start").output()?);
    success(&fixture.command().args(["update", "fixture"]).output()?);
    assert_eq!(fs::read_to_string(&config)?, "preserved operator settings");
    success(&fixture.command().arg("uninstall").output()?);
    let log = fs::read_to_string(fixture.root.path().join("compose-log"))?;
    let validate = log.find("http-vpn-config validate-disable-http");
    let stop = log.find("stop http-vpn");
    let release = log.find("http-vpn-config disable-http");
    assert!(matches!((validate, stop, release), (Some(v), Some(s), Some(r)) if v < s && s < r));
    assert!(log.contains("vpn-config validate"));
    assert!(log.contains("check-vpn --role=browser"));
    assert!(log.contains("down --remove-orphans"));
    assert!(!log.contains("--volumes"));
    assert!(!fixture.bin.join("chromler").exists());
    assert_eq!(fs::read_to_string(credential)?, "fixture credential");
    assert!(config.is_file());
    Ok(())
}

#[test]
fn uninstall_keeps_files_if_ownership_or_compose_down_fails() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    for failure in ["old-name", "other-directory", "down-fails"] {
        let marker = fixture.root.path().join(failure);
        fs::write(&marker, "")?;
        assert!(
            !fixture
                .command()
                .arg("uninstall")
                .output()?
                .status
                .success()
        );
        assert!(fixture.deployment.join("compose.yaml").is_file());
        assert!(fixture.bin.join("chromler").is_file());
        if failure != "down-fails" {
            assert!(
                !fs::read_to_string(fixture.root.path().join("compose-log"))?
                    .contains("down --remove-orphans")
            );
        }
        fs::remove_file(marker)?;
    }
    Ok(())
}

#[test]
fn uninstall_keeps_the_launcher_when_the_compose_file_is_missing() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    fs::remove_file(fixture.deployment.join("compose.yaml"))?;
    let output = fixture.command().arg("uninstall").output()?;
    assert_eq!(output.status.code(), Some(2));
    assert!(fixture.bin.join("chromler").is_file());
    Ok(())
}

#[test]
fn crawl_passes_request_options_in_stdin_and_protects_the_url_in_command_output() -> io::Result<()>
{
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    let url = "https://fixture.test/doc?token=test-only";
    let output = fixture
        .command()
        .args([
            "crawl",
            url,
            "--allow-origin",
            "https://fixture.test",
            "--allow-origin",
            "https://other.test",
            "--expected-selector",
            "main",
            "--timeout-ms",
            "1200",
            "--extra-block-status",
            "406",
            "--json",
        ])
        .output()?;
    success(&output);
    let body: serde_json::Value =
        serde_json::from_slice(&fs::read(fixture.root.path().join("crawl-body"))?)?;
    assert_eq!(
        body,
        serde_json::json!({
            "url":url, "allowedOrigins":["https://fixture.test","https://other.test"],
            "expectedSelector":"main","timeoutMs":1200,"extraBlockStatuses":[406]
        })
    );
    let log = fs::read_to_string(fixture.root.path().join("compose-log"))?;
    assert!(!log.contains("test-only"));
    assert!(!String::from_utf8_lossy(&output.stderr).contains("test-only"));
    let minimal = fixture
        .command()
        .args(["crawl", url, "--allow-origin", "https://fixture.test"])
        .output()?;
    success(&minimal);
    let body: serde_json::Value =
        serde_json::from_slice(&fs::read(fixture.root.path().join("crawl-body"))?)?;
    assert_eq!(
        body,
        serde_json::json!({"url":url,"allowedOrigins":["https://fixture.test"]})
    );
    Ok(())
}

#[test]
fn install_refuses_an_unmanaged_directory_or_launcher() -> io::Result<()> {
    let fixture = Fixture::new()?;
    fs::create_dir(&fixture.deployment)?;
    let unrelated = fixture.deployment.join("existing");
    fs::write(&unrelated, "keep")?;
    assert!(!fixture.install()?.status.success());
    assert_eq!(fs::read_to_string(&unrelated)?, "keep");
    fs::remove_file(unrelated)?;
    fs::create_dir_all(&fixture.bin)?;
    let launcher = fixture.bin.join("chromler");
    fs::write(&launcher, "another program")?;
    assert!(!fixture.install()?.status.success());
    assert_eq!(fs::read_to_string(launcher)?, "another program");
    Ok(())
}

#[test]
fn effective_show_requests_the_full_config_offline_and_preserves_saved_jsonc() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    let root = fixture.root.path();
    let config = fixture.deployment.join("config.jsonc");
    let saved = "{\n  // Operator comment\n  \"version\": 1\n}\n";
    let effective = "{\"version\":1,\"debug\":{\"enabled\":false}}\n";
    fs::write(&config, saved)?;
    fs::write(root.join("capture-config"), "")?;
    fs::write(root.join("effective-config"), effective)?;

    let output = fixture
        .command()
        .args(["config", "show", "--effective"])
        .output()?;
    success(&output);
    assert_eq!(output.stdout, effective.as_bytes());
    let request: serde_json::Value =
        serde_json::from_slice(&fs::read(root.join("config-request"))?)?;
    assert_eq!(
        request,
        serde_json::json!({"action": "get", "source": saved, "path": []}),
    );
    assert_eq!(fs::read_to_string(&config)?, saved);

    let output = fixture.command().args(["config", "show"]).output()?;
    success(&output);
    assert_eq!(output.stdout, saved.as_bytes());
    Ok(())
}

#[test]
fn live_commands_reject_a_different_deployment_with_the_same_project_name() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    fs::write(fixture.root.path().join("other-directory"), "")?;
    for args in [
        &["browser", "status"][..],
        &[
            "crawl",
            "https://fixture.test/",
            "--allow-origin",
            "https://fixture.test",
        ],
    ] {
        let output = fixture.command().args(args).output()?;
        assert!(!output.status.success());
        assert!(
            String::from_utf8_lossy(&output.stderr).contains("different project or deployment")
        );
    }
    Ok(())
}

#[test]
fn retained_volumes_keep_their_owner_after_down() -> io::Result<()> {
    let mut fixture = Fixture::new()?;
    success(&fixture.install()?);
    success(&fixture.command().arg("start").output()?);
    success(&fixture.command().arg("down").output()?);
    let owner = fs::read_to_string(fixture.root.path().join("volume-owner"))?;
    assert_eq!(owner.trim(), fixture.deployment.to_string_lossy());

    let other = fixture.root.path().join("different-deployment");
    fs::create_dir(&other)?;
    for file in ["compose.yaml", ".env"] {
        fs::copy(fixture.deployment.join(file), other.join(file))?;
    }
    fixture.deployment = other;
    let output = fixture.command().arg("start").output()?;
    assert!(!output.status.success());
    assert!(String::from_utf8_lossy(&output.stderr).contains("Retained Docker state belongs"));
    Ok(())
}

#[test]
fn legacy_volumes_are_reserved_only_if_containers_prove_ownership() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    fs::write(fixture.root.path().join("legacy-volumes"), "")?;
    let output = fixture.command().arg("validate").output()?;
    assert!(!output.status.success());
    assert!(String::from_utf8_lossy(&output.stderr).contains("volumes have no recorded owner"));
    assert!(!fixture.root.path().join("volume-owner").exists());

    fs::write(
        fixture.root.path().join("legacy-container"),
        format!("{}\n", fixture.deployment.display()),
    )?;
    success(&fixture.command().arg("down").output()?);
    assert!(fixture.root.path().join("volume-owner").exists());
    Ok(())
}

#[test]
fn http_checks_use_the_tunnel_namespace_when_the_worker_is_stopped() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    fs::write(fixture.root.path().join("http-enabled"), "")?;
    for args in [["apply", "http"], ["check", "http"]] {
        success(&fixture.command().args(args).output()?);
    }
    let log_file = fixture.root.path().join("compose-log");
    let log = fs::read_to_string(&log_file)?;
    assert_eq!(log.matches("http-vpn-check --wait-ms=120000").count(), 2);
    assert!(!log.contains("exec -T worker node /app/build/operator.js check-vpn --role=http"));

    fs::remove_file(fixture.deployment.join("secrets/wireguard.conf"))?;
    success(&fixture.command().args(["check", "http"]).output()?);
    assert_eq!(
        fs::read(fixture.root.path().join("service-config"))?,
        fs::read(fixture.deployment.join("config.jsonc"))?
    );

    fs::write(fixture.root.path().join("worker-running"), "")?;
    success(&fixture.command().args(["check", "http"]).output()?);
    let log = fs::read_to_string(&log_file)?;
    assert_eq!(log.matches("http-vpn-check --wait-ms=120000").count(), 3);
    assert!(log.contains("exec -T worker node /app/build/operator.js check-vpn --role=http"));
    assert_eq!(
        log.matches("exec -T http-vpn /bin/sh /gluetun/wireguard/health.sh")
            .count(),
        4
    );
    Ok(())
}
