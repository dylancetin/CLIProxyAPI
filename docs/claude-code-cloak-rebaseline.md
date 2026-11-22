# Re-baselining the Claude Code cloak

Cloaked Claude requests (any caller that is not a confirmed native Claude Code client) are rewritten to look like one pinned Claude Code release. When Anthropic stops accepting that release, requests fail with errors like:

```
Claude Code 2.1.280 does not support this model; version 2.1.290 or newer is required.
```

Re-baseline to a current release with the steps below. The 2.1.280 → 2.1.330 bump (`fix(claude): bump Claude Code CLI fingerprint baseline to 2.1.330`) is a worked example.

## 1. Capture the new release

Install or update Claude Code, then run:

```bash
go run ./cmd/capture_claude_code            # uses `claude` on PATH
go run ./cmd/capture_claude_code --claude ~/.local/share/claude/versions/<ver> --out /tmp/cc-<ver>
```

Nothing reaches Anthropic. The tool runs a throwaway CA and a local HTTPS proxy, and starts Claude Code with a cleared environment, a temporary config directory, and placeholder OAuth credentials. It captures the interactive `cli` entrypoint, which the cloak imitates, and `sdk-cli` for every model in `--models`. The output is `requests.json` (headers in wire order and casing, full bodies) and `summary.md`.

Limitation: GrowthBook and bootstrap calls get a 404, so server-driven behavior (for example `fallbacks`, or flag-gated betas and prompt blocks) falls back to client defaults. Missing behavior is not proof that the client dropped it. Check the binary first (step 3).

## 2. Diff the capture against the cloak

```bash
CLAUDE_CODE_CAPTURE=/tmp/cc-<ver>/requests.json \
  go test ./internal/runtime/executor -run TestClaudeCodeCaptureMatchesCloak -v
```

For every captured `/v1/messages` request, the test reports:

| Check | Fix it in |
| --- | --- |
| Captured version differs from the cloak baseline | `helps/claude_device_profile.go` (UA, Stainless package and runtime versions, `DefaultClaudeVersion` fallback), the version in `checkSystemInstructionsWithMode` (`claude_executor_cloaking.go`), and `config.example.yaml` `header-defaults` |
| `Anthropic-Beta` differs (missing or extra, in order) | `claudeCodeCLIBetas` and the beta constants and `claudeManagedBetaSet` in `claude_executor_request.go` |
| Header names differ (exact casing) | `claudeWireHeaderCasing`, `applyClaudeHeadersWithNativeProfile` (`claude_executor_request.go`), the HTTP/1.1 order in `helps/utls_client.go`, and the confirmed-client passthrough list |
| Billing header fields differ | `generateBillingHeader` and `checkSystemInstructionsWithSigningModeAt` (`claude_executor_cloaking.go`) |
| `cc_version` fingerprint or `cch` no longer reproduces | `fingerprintSalt` / `computeFingerprint`, `claudeCCHSeed` / `signAnthropicMessagesBody` (`claude_signing.go`) |
| Identity block or `thinking.display` differs | `claudeCodeCLIIdentity`, `claudeModelUsesProgressDisplay` |

It also logs the native system blocks after billing and identity. The cloak sends only billing and identity, so review them for model-specific blocks that appeared or disappeared (2.1.330 dropped the Fable 5.1 "# Reporting outcomes" block, for example).

Re-run until it passes. Then add a regression test with the captured values (see `claude_executor_cli_2330_test.go`), update fixtures that pin the old version (`grep -rn 'claude-cli/2\.1\.<old>' --include=*_test.go internal`), and run `go test ./internal/runtime/executor/...`.

## 3. Read the binary when the capture is not enough

The binary is a large Bun bundle with readable JS. Search for literals and dump around the byte offset, because regexes with long wildcards time out:

```bash
B=~/.local/share/claude/versions/<ver>
grep -a -b -o -F 'tool-provenance-2026-10-26' "$B"
dd if="$B" bs=1 skip=$((OFFSET-1500)) count=3000 2>/dev/null | tr -c '[:print:]' '.'
```

Useful anchors include `x-anthropic-billing-header: cc_version=` (billing fields and their conditions), `x-claude-code-request-class` (request classes), and the beta header strings themselves.

## 4. Check against the real API before deploying

Run the new build as a second instance. Use copies of the config and the Claude auth file, a different `port` and `auth-dir`, and no `--local-model` (the embedded catalog can lag behind). Before starting it, check that the access token's expiry is more than the 4 h Claude refresh lead away, so the copy never rotates the refresh token the live instance depends on. Then send cloaked requests (for example with `User-Agent: opencode/...`) for each model through `/v1/chat/completions` and `/v1/messages`, including a streaming request and a tool-result turn.
