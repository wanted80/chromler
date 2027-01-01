---
name: golang
description: Implement, migrate, test and review Go code in Chromler, including CLI operations, Chrome DevTools Protocol handling, the worker and VPN services.
---

# Go development in Chromler

Read the project rules in AGENTS.md. Keep Go, the module cache, compilation and tests in Docker.
Use the pinned toolchain and go.sum. See docs/docker.md for the check commands.

## Porting and review

- Identify the observable contract before changing code. Use the existing configuration schema, documented commands, HTTP status codes and local fixtures. Compare saved JSON, error responses, exit codes, stdout and stderr. Verify a previously saved cooldown still applies after restarting.
- Keep command parsing separate from service code. Reuse shared model and configuration packages across the host CLI and container. Keep Docker operations on the host side.
- Pass context.Context explicitly. Give the worker ownership of the accepted request deadline and attempt count. Bound each child operation by the remaining budget. Stop timers, unregister listeners and join goroutines on failure, cancellation and shutdown.
- Keep browser lifetime separate from an individual navigation. Check the installed chromedp and cdproto versions when changing event handling. Avoid blocking a protocol reader on a command that needs the same reader. Test event ordering, closed targets and concurrent cancellation.
- Use errors.As and errors.Is to preserve typed failures. Sanitize anything returned to clients or logs. Treat broken persisted state as a failure. Never silently replace it with empty state.
- Test URL normalization and redirects before network access. Exercise denials, rate limits, incomplete bodies, compressed data and tunnel changes with isolated fixtures. Compare request counts as well as output bytes. Use fake transports and temporary deployment directories for lifecycle tests.

## Verification

Run gofmt, go vet, go test and the release build inside Docker. Run the race detector when changing concurrent code. Use network isolation for fixtures and the project VPN rules for authorized external activity. Report which architectures actually executed the tests and which were only cross-compiled.

## Go references

For language and design decisions, consult Google's [Go Style Guide](https://google.github.io/styleguide/go/guide),
[style decisions](https://google.github.io/styleguide/go/decisions) and [best practices](https://google.github.io/styleguide/go/best-practices).
For reviews, check the Go project's [Code Review Comments](https://go.dev/wiki/CodeReviewComments).
This project maintains the skill independently.
