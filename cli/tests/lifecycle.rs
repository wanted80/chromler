//! Exercise the real CLI and filesystem with a process-local Docker substitute.
#![cfg(unix)]
use std::fs;
use std::io::{self, Write};
use std::os::unix::fs::PermissionsExt;
use std::path::PathBuf;
use std::process::{Command, Output, Stdio};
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
  buildx)
    test "$2 $3 $4" = 'imagetools inspect ghcr.io/wanted80/chromler:latest'
    cat "$FIXTURE/release" ;;
  container|image)
    case "$*" in
      *org.opencontainers.image.version*)
        if test -f "$FIXTURE/inspect-error"; then echo 'permission denied' >&2; exit 1; fi
        if test "$1" = container; then
          cat "$FIXTURE/worker-version"
        elif test -f "$FIXTURE/image-version"; then
          cat "$FIXTURE/image-version"
        else
          echo "Error response from daemon: No such image: $5" >&2
          exit 1
        fi ;;
    esac ;;
  pull|build) echo "$*" >>"$FIXTURE/pulls" ;;
  rm) ;;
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
        if test -f "$FIXTURE/browser-disabled"; then browser=0; else browser=1; fi
        if test -f "$FIXTURE/http-enabled"; then http=1; else http=0; fi
        if test -f "$FIXTURE/legacy"; then browser=legacy; fi
        echo "$browser:$http:120"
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
    test "${CHROMLER_IMAGE:-}" = "${EXPECTED_IMAGE_OVERRIDE:-}" || exit 7
    echo "$*" >>"$FIXTURE/compose-log"
    case "$*" in
      *'config --services')
        echo 'vpn-config vpn worker http-vpn-config http-vpn http-vpn-check' | tr ' ' '\n'
        if test ! -f "$FIXTURE/legacy"; then
          echo browser-vpn-config
          if test ! -f "$FIXTURE/broken"; then echo vpn-release; fi
        fi ;;
      *'config --images vpn') echo fixture-vpn ;;
      *'config --format json')
        image=$(sed -n 's/^CHROMLER_IMAGE=//p' "$5")
        image=${CHROMLER_IMAGE:-$image}
        printf '{"name":"fixture","services":{"vpn-config":{"image":"%s"},"worker":{"volumes":[{"type":"bind","target":"/app/config.jsonc","source":"config.jsonc"}]}}}\n' "$image" ;;
      *'Math.ceil('*) exit 7 ;;
      *'vpn-config validate-both') test ! -f "$FIXTURE/invalid-pair" ;;
      *'vpn-config validate-http'|*'vpn-config validate-browser'|*'vpn-config validate')
        test ! -f "$FIXTURE/invalid-input" ;;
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
            "CHROMLER_IMAGE=ghcr.io/wanted80/chromler:1.1.1 # x-release-please-version\nCOMPOSE_PROJECT_NAME=fixture\nHTTP_WIREGUARD_CONFIG=\n",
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
        self.install_image("fixture")
    }

    fn install_image(&self, image: &str) -> io::Result<Output> {
        self.command()
            .args([
                "install",
                "--non-interactive",
                "--image",
                image,
                "--bin-dir",
            ])
            .arg(&self.bin)
            .arg("--wireguard")
            .arg(self.root.path().join("provider.conf"))
            .output()
    }

    fn release(version: &str) -> io::Result<Self> {
        let fixture = Self::new()?;
        success(&fixture.install_image("ghcr.io/wanted80/chromler:1.1.1")?);
        // Older launchers left this empty after an explicit tag or digest.
        fs::write(fixture.deployment.join(".chromler-track"), "")?;
        fs::write(fixture.root.path().join("worker-running"), "")?;
        fs::write(fixture.root.path().join("worker-version"), "1.1.1")?;
        let bundle = fixture.root.path().join("bundle");
        fs::write(bundle.join("chromler"), format!("CLI {version}"))?;
        fs::write(bundle.join("compose.yaml"), format!("Compose {version}"))?;
        fs::write(
            bundle.join(".env.example"),
            format!(
                "CHROMLER_IMAGE=ghcr.io/wanted80/chromler:{version} # x-release-please-version\n"
            ),
        )?;
        fs::write(
            fixture.root.path().join("release"),
            format!("sha256:{} {version} {version} \n", "a".repeat(64)),
        )?;
        Ok(fixture)
    }

    fn answer_update(&self, answer: &str) -> io::Result<Output> {
        let mut child = self
            .command()
            .arg("update")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()?;
        child
            .stdin
            .take()
            .ok_or_else(|| io::Error::other("missing stdin"))?
            .write_all(answer.as_bytes())?;
        child.wait_with_output()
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
fn outdated_and_declining_an_update_preserve_the_pinned_deployment() -> io::Result<()> {
    let f = Fixture::release("1.1.10")?;
    let env = f.deployment.join(".env");
    let original = fs::read(&env)?;
    let check = f.command().arg("outdated").output()?;
    success(&check);
    let report = String::from_utf8_lossy(&check.stdout);
    assert!(
        report.contains("1.1.1") && report.contains("1.1.10") && report.contains("chromler update")
    );
    for answer in ["n\n", "\n"] {
        let declined = f.answer_update(answer)?;
        success(&declined);
        assert!(String::from_utf8_lossy(&declined.stderr).contains("1.1.1 to 1.1.10"));
    }
    let eof = f.command().arg("update").output()?;
    assert!(!eof.status.success());
    assert!(String::from_utf8_lossy(&eof.stderr).contains("--yes"));
    assert_eq!(fs::read(env)?, original);
    assert!(!f.root.path().join("pulls").exists());
    assert!(!f.root.path().join("volume-owner").exists());
    assert!(!fs::read_to_string(f.root.path().join("compose-log"))?.contains(" stop "));
    Ok(())
}

#[test]
fn plain_update_replaces_an_old_official_pin_with_the_confirmed_digest() -> io::Result<()> {
    for unattended in [false, true] {
        let f = Fixture::release("1.1.10")?;
        let result = if unattended {
            f.command()
                .env("CHROMLER_IMAGE", "stale")
                .args(["update", "--yes"])
                .output()?
        } else {
            f.answer_update("Yes\n")?
        };
        success(&result);
        let image = format!("ghcr.io/wanted80/chromler@sha256:{}", "a".repeat(64));
        assert_eq!(
            fs::read_to_string(f.root.path().join("pulls"))?,
            format!("pull {image}\n")
        );
        assert!(
            fs::read_to_string(f.deployment.join(".env"))?
                .contains(&format!("CHROMLER_IMAGE={image}\n"))
        );
        assert_eq!(
            fs::read_to_string(f.deployment.join(".chromler-track"))?,
            "latest"
        );
        assert!(
            fs::read_to_string(f.root.path().join("compose-log"))?
                .contains("check-vpn --role=browser")
        );
        fs::write(f.root.path().join("worker-version"), "1.1.10")?;
        let again = f.command().arg("update").output()?;
        success(&again);
        assert!(String::from_utf8_lossy(&again.stdout).contains("up to date"));
        assert_eq!(
            fs::read_to_string(f.root.path().join("pulls"))?,
            format!("pull {image}\n")
        );
    }
    Ok(())
}

#[test]
fn latest_version_does_not_prompt_pull_or_restart() -> io::Result<()> {
    let f = Fixture::release("1.1.1")?;
    for action in ["outdated", "update"] {
        let output = f.command().arg(action).output()?;
        success(&output);
        assert!(String::from_utf8_lossy(&output.stdout).contains("up to date"));
    }
    assert!(!f.root.path().join("pulls").exists());
    assert!(!fs::read_to_string(f.root.path().join("compose-log"))?.contains(" stop "));
    Ok(())
}

#[test]
fn outdated_uses_the_running_worker_before_the_local_image() -> io::Result<()> {
    let f = Fixture::release("1.1.10")?;
    let root = f.root.path();
    fs::copy(
        root.join("bundle/.env.example"),
        f.deployment.join(".env.example"),
    )?;
    fs::write(root.join("image-version"), "1.1.10")?;
    fs::write(root.join("worker-version"), "1.1.9")?;
    let active = f.command().arg("outdated").output()?;
    success(&active);
    let report = String::from_utf8_lossy(&active.stdout);
    assert!(report.contains("1.1.9") && report.contains("chromler update"));
    fs::remove_file(root.join("worker-running"))?;
    let stopped = f.command().arg("outdated").output()?;
    success(&stopped);
    assert!(String::from_utf8_lossy(&stopped.stdout).contains("1.1.10 is up to date"));
    assert!(!root.join("pulls").exists());
    Ok(())
}

#[test]
fn refreshed_latest_image_does_not_hide_an_older_managed_bundle() -> io::Result<()> {
    for running in [false, true] {
        let f = Fixture::release("1.1.10")?;
        let root = f.root.path();
        let env = f.deployment.join(".env");
        fs::write(&env, fs::read_to_string(&env)?.replace(":1.1.1", ":latest"))?;
        fs::write(root.join("image-version"), "1.1.10")?;
        fs::write(root.join("worker-version"), "1.1.10")?;
        if !running {
            fs::remove_file(root.join("worker-running"))?;
        }
        let check = f.command().arg("outdated").output()?;
        success(&check);
        let report = String::from_utf8_lossy(&check.stdout);
        assert!(
            report.contains("1.1.1 ") && report.contains("chromler update"),
            "{report}"
        );
        assert!(!root.join("pulls").exists());
        let update = f.answer_update("y\n")?;
        success(&update);
        assert!(String::from_utf8_lossy(&update.stderr).contains("1.1.1 to 1.1.10"));
        assert_eq!(fs::read_to_string(f.bin.join("chromler"))?, "CLI 1.1.10");
        assert_eq!(
            fs::read_to_string(f.deployment.join("compose.yaml"))?,
            "Compose 1.1.10"
        );
        assert!(fs::read_to_string(env)?.contains("chromler@sha256:"));
    }
    Ok(())
}

#[test]
fn stopped_install_can_update_or_restore_a_pruned_image() -> io::Result<()> {
    for target in ["1.1.10", "1.1.1"] {
        let f = Fixture::release(target)?;
        let root = f.root.path();
        fs::remove_file(root.join("worker-running"))?;
        let check = f.command().arg("outdated").output()?;
        success(&check);
        let report = String::from_utf8_lossy(&check.stdout);
        assert!(report.contains("missing") && report.contains("chromler update"));
        let cancelled = f.answer_update("\n")?;
        success(&cancelled);
        if target == "1.1.1" {
            assert!(
                String::from_utf8_lossy(&cancelled.stderr)
                    .contains("Restore the Chromler 1.1.1 image")
            );
        }
        assert!(!root.join("pulls").exists());
        success(&f.command().args(["update", "--yes"]).output()?);
        assert_eq!(
            fs::read_to_string(root.join("pulls"))?,
            format!("pull ghcr.io/wanted80/chromler@sha256:{}\n", "a".repeat(64))
        );
    }
    Ok(())
}

#[test]
fn inspection_errors_do_not_trigger_image_recovery() -> io::Result<()> {
    let f = Fixture::release("1.1.10")?;
    let root = f.root.path();
    fs::remove_file(root.join("worker-running"))?;
    fs::write(root.join("inspect-error"), "")?;
    let failed = f.command().args(["update", "--yes"]).output()?;
    assert!(!failed.status.success());
    assert!(String::from_utf8_lossy(&failed.stderr).contains("permission denied"));
    assert!(!root.join("pulls").exists());
    assert!(!fs::read_to_string(root.join("compose-log"))?.contains(" stop "));
    Ok(())
}

#[test]
fn an_older_component_does_not_authorize_downgrading_the_other() -> io::Result<()> {
    let f = Fixture::release("1.1.9")?;
    let root = f.root.path();
    for (bundle, worker) in [("1.1.10", "1.1.1"), ("1.1.1", "1.1.10")] {
        fs::write(
            f.deployment.join(".env.example"),
            format!("CHROMLER_IMAGE=ghcr.io/wanted80/chromler:{bundle}\n"),
        )?;
        fs::write(root.join("worker-version"), worker)?;
        let check = f.command().args(["update", "--yes"]).output()?;
        success(&check);
        assert!(String::from_utf8_lossy(&check.stdout).contains("1.1.10 is newer"));
    }
    assert!(!root.join("pulls").exists());
    assert!(!fs::read_to_string(root.join("compose-log"))?.contains(" stop "));
    Ok(())
}

#[test]
fn unmanaged_compose_preserves_the_shell_image_override() -> io::Result<()> {
    let f = Fixture::release("1.1.10")?;
    fs::remove_file(f.deployment.join(".chromler-install"))?;
    let result = f
        .command()
        .env("CHROMLER_IMAGE", "chromler:local")
        .env("EXPECTED_IMAGE_OVERRIDE", "chromler:local")
        .arg("validate")
        .output()?;
    success(&result);
    Ok(())
}

#[test]
fn unmanaged_outdated_reports_versions_without_suggesting_a_managed_update() -> io::Result<()> {
    let f = Fixture::release("1.1.10")?;
    fs::remove_file(f.deployment.join(".chromler-install"))?;
    let check = f.command().arg("outdated").output()?;
    success(&check);
    let report = String::from_utf8_lossy(&check.stdout);
    assert!(report.contains("1.1.1 ") && report.contains("1.1.10"));
    assert!(!report.contains("chromler update"), "{report}");
    assert!(!f.root.path().join("pulls").exists());
    Ok(())
}

#[test]
fn update_never_downgrades_or_guesses_missing_release_metadata() -> io::Result<()> {
    let f = Fixture::release("1.1.0")?;
    let root = f.root.path();
    let ahead = f.command().args(["update", "-y"]).output()?;
    success(&ahead);
    assert!(String::from_utf8_lossy(&ahead.stdout).contains("newer"));
    let digest = "a".repeat(64);
    for bad in [
        "sha256:bad 1.1.3".to_owned(),
        format!("sha256:{digest} 1.1.3  \n"),
        format!("sha256:{digest} 1.1.2 1.1.3"),
        format!("sha256:{digest} invalid"),
    ] {
        fs::write(root.join("release"), bad)?;
        assert!(
            !f.command()
                .args(["update", "-y"])
                .output()?
                .status
                .success()
        );
    }
    fs::remove_file(root.join("release"))?;
    assert!(!f.command().arg("outdated").output()?.status.success());
    assert!(
        !f.command()
            .args(["update", "-y"])
            .output()?
            .status
            .success()
    );
    assert!(!root.join("pulls").exists());
    assert!(!fs::read_to_string(root.join("compose-log"))?.contains(" stop "));
    Ok(())
}

#[test]
fn custom_images_and_source_builds_keep_their_update_source() -> io::Result<()> {
    let f = Fixture::new()?;
    let root = f.root.path();
    let custom = "ghcr.io/wanted80/chromler-custom:prod";
    success(&f.install_image(custom)?);
    success(&f.command().arg("update").output()?);
    assert_eq!(
        fs::read_to_string(root.join("pulls"))?,
        format!("pull {custom}\n")
    );
    fs::write(root.join("Dockerfile"), "")?;
    fs::write(
        f.deployment.join(".chromler-source"),
        root.as_os_str().as_encoded_bytes(),
    )?;
    success(&f.command().arg("update").output()?);
    assert!(fs::read_to_string(root.join("pulls"))?.contains("build --tag chromler:local"));
    Ok(())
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
    let validate = log.find("vpn-release validate-disable-http");
    let stop = log.find("stop http-vpn");
    let release = log.find("vpn-release disable-http");
    assert!(matches!((validate, stop, release), (Some(v), Some(s), Some(r)) if v < s && s < r));
    assert!(log.contains("browser-vpn-config validate"));
    assert!(log.contains("check-vpn --role=browser"));
    assert!(log.contains("down --remove-orphans"));
    assert!(!log.contains("--volumes"));
    assert!(!fixture.bin.join("chromler").exists());
    assert_eq!(fs::read_to_string(credential)?, "fixture credential");
    assert!(config.is_file());
    Ok(())
}

#[test]
fn rollback_uses_the_previous_bundle_protocol_for_both_supported_modes() -> io::Result<()> {
    for http in [false, true] {
        let fixture = Fixture::new()?;
        success(&fixture.install()?);
        let root = fixture.root.path();
        fs::write(root.join("legacy"), "")?;
        if http {
            fs::write(root.join("http-enabled"), "")?;
            fs::write(root.join("worker-running"), "")?;
        }
        success(&fixture.command().args(["update", "legacy"]).output()?);
        let log = fs::read_to_string(root.join("compose-log"))?;
        assert!(log.contains(" vpn-config validate"));
        assert!(log.contains(" vpn-config browser"));
        assert!(!log.contains("browser-vpn-config"));
        assert!(!log.contains("vpn-release"));
        if http {
            assert!(log.contains("http-vpn-config http"));
            assert!(log.contains("check-vpn --role=http"));
        } else {
            assert!(log.contains("http-vpn-config validate-disable-http"));
            assert!(log.contains("http-vpn-config disable-http"));
        }
    }
    Ok(())
}

#[test]
fn incompatible_setup_services_do_not_replace_the_installed_bundle() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    let root = fixture.root.path();
    fs::write(root.join("broken"), "")?;
    fs::write(root.join("bundle/chromler"), "replacement")?;
    fs::write(root.join("bundle/compose.yaml"), "replacement")?;
    let result = fixture.command().args(["update", "broken"]).output()?;
    assert!(!result.status.success());
    assert!(String::from_utf8_lossy(&result.stderr).contains("incompatible"));
    assert_eq!(
        fs::read_to_string(fixture.bin.join("chromler"))?,
        "chromler"
    );
    assert_eq!(
        fs::read_to_string(fixture.deployment.join("compose.yaml"))?,
        "compose.yaml"
    );
    assert!(!fs::read_to_string(root.join("compose-log"))?.contains(" stop "));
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
fn crawl_forwards_json_response_type_independently_of_the_envelope() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    let args = [
        "crawl",
        "https://fixture.test/feed",
        "--allow-origin",
        "https://fixture.test",
        "--response-type",
        "json",
    ];
    for envelope in [false, true] {
        let mut command = fixture.command();
        command.args(args);
        if envelope {
            command.arg("--json");
        }
        success(&command.output()?);
        let body: serde_json::Value =
            serde_json::from_slice(&fs::read(fixture.root.path().join("crawl-body"))?)?;
        assert_eq!(body["responseType"], "json");
    }
    let conflict = fixture
        .command()
        .args(args)
        .args(["--expected-selector", "main"])
        .output()?;
    assert!(!conflict.status.success());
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
fn swap_validates_the_new_pair_before_stopping_any_service() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    let root = fixture.root.path();
    fs::write(root.join("http-enabled"), "")?;
    fs::write(root.join("invalid-pair"), "")?;
    let log_file = root.join("compose-log");
    fs::write(&log_file, "")?;
    let invalid = fixture.command().arg("swap-pools").output()?;
    assert!(!invalid.status.success());
    let log = fs::read_to_string(&log_file)?;
    assert!(log.contains("vpn-config validate-both"));
    assert!(!log.contains(" stop "));
    assert!(!log.contains("offline-both"));

    fs::remove_file(root.join("invalid-pair"))?;
    fs::write(&log_file, "")?;
    success(&fixture.command().arg("swap-pools").output()?);
    let log = fs::read_to_string(&log_file)?;
    let validation = log.find("vpn-config validate-both");
    let stop = log.find("stop worker vpn http-vpn");
    let stage = log.find("vpn-config offline-both");
    assert!(matches!((validation, stop, stage), (Some(v), Some(s), Some(r)) if v < s && s < r));
    Ok(())
}

#[test]
fn shared_wireguard_install_keeps_one_credential_path() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(
        &fixture
            .command()
            .args([
                "install",
                "--non-interactive",
                "--image",
                "fixture",
                "--bin-dir",
            ])
            .arg(&fixture.bin)
            .arg("--wireguard")
            .arg(fixture.root.path().join("provider.conf"))
            .args(["--http-provider", "airvpn"])
            .output()?,
    );
    assert!(fixture.deployment.join("secrets/wireguard.conf").is_file());
    assert!(
        !fixture
            .deployment
            .join("secrets/http-wireguard.conf")
            .exists()
    );
    assert!(
        fs::read_to_string(fixture.deployment.join(".env"))?.contains("HTTP_WIREGUARD_CONFIG=\n")
    );
    Ok(())
}

#[test]
fn http_only_install_start_and_update_never_start_the_browser() -> io::Result<()> {
    let fixture = Fixture::new()?;
    let root = fixture.root.path();
    success(
        &fixture
            .command()
            .args([
                "install",
                "--non-interactive",
                "--image",
                "fixture",
                "--bin-dir",
            ])
            .arg(&fixture.bin)
            .args(["--http-only", "--http-wireguard"])
            .arg(root.join("provider.conf"))
            .output()?,
    );
    assert!(
        fixture
            .deployment
            .join("secrets/http-wireguard.conf")
            .is_file()
    );
    assert!(!fixture.deployment.join("secrets/wireguard.conf").exists());
    assert!(
        fs::read_to_string(fixture.deployment.join(".env"))?
            .contains("HTTP_WIREGUARD_CONFIG=./secrets/http-wireguard.conf")
    );
    fs::write(root.join("http-enabled"), "")?;
    fs::write(root.join("browser-disabled"), "")?;
    success(&fixture.command().arg("validate").output()?);
    success(&fixture.command().arg("start").output()?);
    success(&fixture.command().args(["update", "fixture"]).output()?);
    let log = fs::read_to_string(root.join("compose-log"))?;
    assert!(log.contains("http-vpn-config validate"));
    assert!(log.contains("vpn-release disable-browser"));
    assert_eq!(log.matches("http-vpn-check --wait-ms=120000").count(), 2);
    assert!(!log.contains(" browser-vpn-config "));
    assert!(!log.contains(" vpn-config "));
    assert!(!log.contains("exec -T worker"));
    assert!(
        log.lines()
            .filter(|line| line.contains(" up "))
            .all(|line| line.ends_with(" http-vpn"))
    );
    assert!(
        !fixture
            .command()
            .arg("swap-pools")
            .output()?
            .status
            .success()
    );
    Ok(())
}

#[test]
fn targeted_commands_leave_the_other_vpn_running_and_full_start_uses_both() -> io::Result<()> {
    let fixture = Fixture::new()?;
    success(&fixture.install()?);
    let root = fixture.root.path();
    fs::write(root.join("http-enabled"), "")?;
    let log_file = root.join("compose-log");
    for role in ["browser", "http"] {
        fs::write(&log_file, "")?;
        fs::write(root.join("invalid-input"), "")?;
        assert!(
            !fixture
                .command()
                .args(["apply", role])
                .output()?
                .status
                .success()
        );
        assert!(!fs::read_to_string(&log_file)?.contains(" stop "));
        fs::remove_file(root.join("invalid-input"))?;
        for action in ["apply", "stop"] {
            success(&fixture.command().args([action, role]).output()?);
        }
        let log = fs::read_to_string(&log_file)?;
        assert!(!log.contains(" vpn-config "));
        if role == "browser" {
            assert!(log.contains("browser-vpn-config validate-browser"));
            assert!(log.contains("stop worker vpn"));
            assert!(!log.contains("http-vpn"));
        } else {
            assert!(log.contains("http-vpn-config validate-http"));
            assert!(log.contains("stop http-vpn"));
            assert!(!log.contains("stop worker"));
            assert!(!log.contains(" browser-vpn-config "));
            assert!(!log.contains("exec -T worker"));
        }
    }
    fs::write(&log_file, "")?;
    fs::write(root.join("worker-running"), "")?;
    success(&fixture.command().arg("start").output()?);
    let log = fs::read_to_string(log_file)?;
    assert!(log.contains(" vpn-config validate"));
    assert!(log.contains("check-vpn --role=browser"));
    assert!(log.contains("check-vpn --role=http"));
    assert!(!log.contains("http-vpn-check"));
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
