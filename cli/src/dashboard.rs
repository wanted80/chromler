use crate::deployment::Deployment;
use crate::error::{Error, Result};
use crossterm::cursor::{Hide, MoveTo, Show};
use crossterm::event::{self, Event, KeyCode, KeyEventKind, KeyModifiers};
use crossterm::style::{Attribute, Color, Print, SetAttribute, SetForegroundColor};
use crossterm::terminal::{self, Clear, ClearType, EnterAlternateScreen, LeaveAlternateScreen};
use crossterm::{execute, queue};
use serde_json::Value;
use std::io::{self, IsTerminal, Write};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

#[derive(Clone, Copy, PartialEq, Eq)]
enum View {
    Overview,
    Diagnostics,
}

struct Screen;

impl Screen {
    fn enter() -> Result<Self> {
        terminal::enable_raw_mode().map_err(|error| Error::io("Open terminal input", error))?;
        let screen = Self;
        execute!(io::stdout(), EnterAlternateScreen, Hide)
            .map_err(|error| Error::io("Open dashboard", error))?;
        Ok(screen)
    }
}

impl Drop for Screen {
    fn drop(&mut self) {
        let _ = execute!(
            io::stdout(),
            SetAttribute(Attribute::Reset),
            Show,
            LeaveAlternateScreen
        );
        let _ = terminal::disable_raw_mode();
    }
}

pub(crate) fn open(deployment: &Deployment) -> Result<()> {
    if !io::stdin().is_terminal() || !io::stdout().is_terminal() {
        return Err(Error::input(
            "The dashboard needs a terminal. Run chromler status for a plain snapshot.",
        ));
    }
    let _screen = Screen::enter()?;
    let colors = std::env::var_os("NO_COLOR").is_none_or(|value| value.is_empty());
    let mut view = View::Overview;
    loop {
        let snapshot = snapshot(deployment, view).ok();
        let data = snapshot.as_ref();
        let interval = data
            .and_then(|data| data["pollIntervalMs"].as_u64())
            .unwrap_or(2000)
            .clamp(1000, 5000);
        draw(view, data, colors).map_err(|error| Error::io("Draw dashboard", error))?;
        let deadline = std::time::Instant::now() + Duration::from_millis(interval);
        loop {
            let time = deadline.saturating_duration_since(std::time::Instant::now());
            if !event::poll(time).map_err(|error| Error::io("Read dashboard input", error))? {
                break;
            }
            match event::read().map_err(|error| Error::io("Read dashboard input", error))? {
                Event::Key(key) if key.kind == KeyEventKind::Press => match key.code {
                    KeyCode::Esc | KeyCode::Char('q' | 'Q') => return Ok(()),
                    KeyCode::Char('c') if key.modifiers.contains(KeyModifiers::CONTROL) => {
                        return Ok(());
                    }
                    KeyCode::Char('1') => {
                        view = View::Overview;
                        break;
                    }
                    KeyCode::Char('2') => {
                        view = View::Diagnostics;
                        break;
                    }
                    KeyCode::Tab | KeyCode::BackTab => {
                        view = if view == View::Overview {
                            View::Diagnostics
                        } else {
                            View::Overview
                        };
                        break;
                    }
                    KeyCode::Char('r' | 'R') => break,
                    _ => {}
                },
                Event::Resize(_, _) => draw(view, data, colors)
                    .map_err(|error| Error::io("Resize dashboard", error))?,
                _ => {}
            }
        }
    }
}

pub(crate) fn print_status(deployment: &Deployment) -> Result<()> {
    deployment.compose(&["ps", "-a"])?;
    if deployment
        .capture(&["ps", "--status", "running", "-q", "worker"])?
        .trim()
        .is_empty()
    {
        println!("Worker stopped. Use chromler check http to verify a running HTTP VPN.");
        return Ok(());
    }
    let data = snapshot(deployment, View::Overview)?;
    let mut rows = Vec::new();
    overview(&data, &mut rows);
    let mut out = io::stdout().lock();
    for (_, row) in rows {
        writeln!(out, "{row}").map_err(|error| Error::io("Print worker status", error))?;
    }
    Ok(())
}

fn snapshot(deployment: &Deployment, view: View) -> Result<Value> {
    let mut args = vec![
        "exec",
        "-T",
        "worker",
        "node",
        "/app/build/dashboard-data.js",
    ];
    if view == View::Diagnostics {
        args.push("--observe");
    }
    let mut command = deployment.compose_command()?;
    command.args(args);
    let output = command
        .output()
        .map_err(|error| Error::io("Connect to worker", error))?;
    if !output.status.success() {
        return Err(Error::docker("Worker status unavailable."));
    }
    serde_json::from_slice(&output.stdout).map_err(|_| Error::config("Invalid worker status."))
}

type Row = (Color, String);

fn draw(view: View, data: Option<&Value>, colors: bool) -> io::Result<()> {
    let (width, height) = terminal::size()?;
    let mut out = io::stdout().lock();
    queue!(out, MoveTo(0, 0), Clear(ClearType::All))?;
    if width == 0 || height == 0 {
        return out.flush();
    }
    let mut rows = vec![
        (Color::Cyan, "  CHROMLER  /  Dashboard".to_owned()),
        (
            Color::DarkCyan,
            match view {
                View::Overview => "  OVERVIEW",
                View::Diagnostics => "  DIAGNOSTICS",
            }
            .to_owned(),
        ),
        (Color::Reset, String::new()),
    ];
    match (view, data) {
        (View::Overview, Some(data)) => overview(data, &mut rows),
        (View::Diagnostics, Some(data)) => observations(data, &mut rows),
        (_, None) => rows.push((
            Color::Yellow,
            "  Worker unavailable. Run chromler start or inspect chromler logs worker.".to_owned(),
        )),
    }
    for (row, (color, text)) in (0..height.saturating_sub(2)).zip(rows) {
        line(&mut out, row, width, color, &text, colors)?;
    }
    let shortcuts = if width >= 55 {
        "  1 Overview    2 Diagnostics    R Refresh    Q Quit"
    } else {
        "  1 View  2 Debug  R Refresh  Q Quit"
    };
    line(
        &mut out,
        height - 1,
        width,
        Color::DarkCyan,
        shortcuts,
        colors,
    )?;
    out.flush()
}

fn line(
    out: &mut impl Write,
    row: u16,
    width: u16,
    color: Color,
    text: &str,
    colors: bool,
) -> io::Result<()> {
    let cropped: String = text
        .chars()
        .take(usize::from(width.saturating_sub(1)))
        .collect();
    queue!(out, MoveTo(0, row))?;
    if colors {
        queue!(out, SetForegroundColor(color))?;
    }
    queue!(out, Print(cropped))?;
    if colors {
        queue!(out, SetForegroundColor(Color::Reset))?;
    }
    Ok(())
}

fn overview(data: &Value, rows: &mut Vec<Row>) {
    let status = &data["status"];
    for (role, title, provider, enabled) in [
        ("browser", "Browser VPN", "browserProvider", true),
        (
            "http",
            "HTTP VPN",
            "httpProvider",
            data["httpEnabled"] == true,
        ),
    ] {
        let vpn = &status["vpnMetadata"][role];
        let (color, label) = if !enabled {
            (Color::DarkGrey, "Disabled")
        } else if vpn["healthy"] != true {
            (Color::Yellow, "Unavailable")
        } else if role == "http" && !vpn["failureReason"].is_null() {
            (Color::Yellow, "Verification failed")
        } else if vpn["verified"] == true {
            (Color::Green, "Verified")
        } else if role == "http" && vpn["source"] == "gluetun" {
            (Color::Green, "Healthy (Gluetun)")
        } else {
            (Color::Yellow, "Awaiting verification")
        };
        rows.push((color, format!("  {title:>12}   {label}")));
        if enabled {
            rows.push((
                Color::Reset,
                format!(
                    "                 {}  ·  {}  ·  {}",
                    text(&data[provider]),
                    text(&vpn["country"]),
                    text(&vpn["exitIp"])
                ),
            ));
        }
    }
    let ready = status["ready"] == true;
    let (color, label) = if ready {
        (Color::Green, "Ready")
    } else {
        (Color::Yellow, "Unavailable")
    };
    rows.extend([
        (Color::Reset, String::new()),
        (color, format!("        Worker   {label}")),
        (
            Color::Reset,
            format!(
                "                 Browser {}",
                text(&status["browserVersion"])
            ),
        ),
        (
            Color::Reset,
            format!(
                "                 {} queued  ·  {} completed  ·  {} failed",
                count(&status["queued"]),
                count(&status["completed"]),
                count(&status["failed"])
            ),
        ),
        (
            Color::Reset,
            format!(
                "                 {} site cooldowns  ·  Maintenance {}",
                cooling_sites(status),
                text(&status["maintenance"]["phase"])
            ),
        ),
    ]);
}

fn cooling_sites(status: &Value) -> usize {
    if let Some(total) = status["coolingSites"].as_u64() {
        return usize::try_from(total).unwrap_or(usize::MAX);
    }
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_millis();
    status["sites"].as_object().map_or(0, |sites| {
        sites
            .values()
            .filter(|site| u128::from(count(&site["retryAt"])) > now)
            .count()
    })
}

fn observations(data: &Value, rows: &mut Vec<Row>) {
    if data["debugEnabled"] != true {
        rows.push((
            Color::Yellow,
            "  Set debug.enabled to true and run chromler apply debug.".to_owned(),
        ));
        return;
    }
    let details = &data["observations"];
    if details.is_null() || details["unavailable"] == true || details["truncated"] == true {
        rows.push((
            Color::Yellow,
            "  Diagnostic snapshot unavailable.".to_owned(),
        ));
        return;
    }
    for (key, title) in [("active", "Active crawl"), ("latest", "Latest outcome")] {
        rows.push((Color::Cyan, format!("  {title}")));
        let item = &details[key];
        if item.is_null() {
            rows.push((Color::DarkGrey, "    No activity observed".to_owned()));
        } else {
            rows.push((
                Color::Reset,
                format!("    {}  ·  {}", text(&item["url"]), text(&item["phase"])),
            ));
            rows.push((
                Color::Reset,
                format!(
                    "    {} requests  ·  {} responses  ·  {} failed",
                    count(&item["resources"]["requested"]),
                    count(&item["resources"]["responses"]),
                    count(&item["resources"]["failed"])
                ),
            ));
            if !item["outcome"].is_null() {
                rows.push((
                    Color::Green,
                    format!("    {}", text(&item["outcome"]["code"])),
                ));
            }
        }
        rows.push((Color::Reset, String::new()));
    }
    rows.push((
        Color::DarkCyan,
        "  Observations expire after you leave this tab.".to_owned(),
    ));
}

fn count(value: &Value) -> u64 {
    value.as_u64().unwrap_or(0)
}

fn text(value: &Value) -> String {
    value
        .as_str()
        .filter(|value| !value.is_empty())
        .map_or_else(
            || "—".to_owned(),
            |value| {
                value
                    .chars()
                    .filter(|character| !character.is_control())
                    .take(100)
                    .collect()
            },
        )
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn overview_distinguishes_healthy_and_independently_verified_exits() {
        for (verified, label) in [(false, "Awaiting verification"), (true, "Verified")] {
            let data = json!({"status":{"vpnMetadata":{"browser":{
                "healthy": true, "source": "gluetun", "verified": verified
            }}}});
            let mut rows = Vec::new();
            overview(&data, &mut rows);
            assert!(rows[0].1.ends_with(label));
        }
    }

    #[test]
    fn overview_shows_http_health_between_independent_checks() {
        let failed = Some("verification failed: lookup unavailable");
        for (verified, verified_at, failure, label) in [
            (false, None, None, "Healthy (Gluetun)"),
            (true, Some(1000), None, "Verified"),
            (false, Some(1000), None, "Healthy (Gluetun)"),
            (true, Some(1000), failed, "Verification failed"),
            (false, Some(1000), failed, "Verification failed"),
        ] {
            let data = json!({
                "httpEnabled": true,
                "status": {"vpnMetadata": {"http": {
                    "healthy": true, "source": "gluetun", "verified": verified,
                    "verifiedAt": verified_at, "failureReason": failure
                }}}
            });
            let mut rows = Vec::new();
            overview(&data, &mut rows);
            assert!(rows[2].1.ends_with(label), "{}", rows[2].1);
        }
    }
}
