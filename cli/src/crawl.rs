use crate::cli::CrawlOptions;
use crate::deployment::Deployment;
use crate::docker;
use crate::error::{Error, Result};
use serde_json::json;

const CLIENT: &str = r#"
import { readFileSync } from 'node:fs';
import { request, Agent } from 'node:http';
import { pipeline } from 'node:stream/promises';
const body = readFileSync(0);
const agent = new Agent({ proxyEnv: {}, keepAlive: false });
try {
  const response = await new Promise((resolve, reject) => {
    const headers = { 'Content-Type': 'application/json', 'Content-Length': body.length };
    if (process.argv[1] === 'json') headers.Accept = 'application/json';
    const call = request({ host: '127.0.0.1', port: 3000, path: '/crawl', method: 'POST', agent, headers }, resolve);
    call.once('error', reject);
    call.end(body);
  });
  const success = response.statusCode === 200;
  if (!success) process.exitCode = 1;
  await pipeline(response, success ? process.stdout : process.stderr);
} catch {
  console.error('Could not complete the request to the running worker');
  process.exitCode = 1;
} finally {
  agent.destroy();
}
"#;

pub(crate) fn submit(deployment: &Deployment, options: CrawlOptions) -> Result<()> {
    let mut request = json!({ "url": options.url, "allowedOrigins": options.allowed_origins });
    if let Some(selector) = options.expected_selector {
        request["expectedSelector"] = json!(selector);
    }
    if let Some(response_type) = options.response_type {
        request["responseType"] = json!(response_type);
    }
    if let Some(timeout) = options.timeout_ms {
        request["timeoutMs"] = json!(timeout);
    }
    if !options.extra_block_statuses.is_empty() {
        request["extraBlockStatuses"] = json!(options.extra_block_statuses);
    }
    let body = request.to_string();
    if body.len() > 16 * 1024 {
        return Err(Error::input("The crawl request exceeds 16 KiB."));
    }
    let format = if options.json { "json" } else { "raw" };
    let mut command = deployment.compose_command()?;
    command.args([
        "exec",
        "-T",
        "worker",
        "node",
        "--input-type=module",
        "-e",
        CLIENT,
        format,
    ]);
    command.stdin(docker::input_stream(
        "Prepare crawl request",
        body.as_bytes(),
    )?);
    docker::run(command, "Submit crawl")
}
