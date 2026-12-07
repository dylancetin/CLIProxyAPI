# Re-baselining the Claude Code cloak

Cloaked Claude requests (any caller that is not a confirmed native Claude Code client) are rewritten to look like one pinned Claude Code release. When Anthropic stops accepting that release, requests fail with errors like:

```
Claude Code 2.1.280 does not support this model; version 2.1.290 or newer is required.
```

Re-baseline to a current release with the steps below. The 2.1.321 → 2.1.337 bump (`fix(claude): bump Claude Code CLI fingerprint baseline to 2.1.337`) is a worked example.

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
| `x-claude-code-request-class`, `x-claude-1p-request-class`, `x-claude-code-sandy-plover` values or prompt-ID presence differ | the first-party header block in `applyClaudeHeadersWithNativeProfile` (`claude_executor_request.go`) |
| Billing header fields, `cc_turn_origin`, `cc_prompt_index` or `cc_turn_index` differ | `generateBillingHeaderWithTurn` and `claudeBillingTurnPosition` (`claude_executor_cloaking.go`), and the counters in `helps.BeginClaudeContinuityWithCounters` |
| `cc_version` fingerprint or `cch` no longer reproduces | `fingerprintSalt` / `computeFingerprint`, `claudeCCHSeed` / `signAnthropicMessagesBody` (`claude_signing.go`) |
| Identity block or `thinking.display` differs | `claudeCodeCLIIdentity`, `claudeModelUsesProgressDisplay` |

The billing check runs the real cloaking path (`applyCloaking` with a fresh continuity state and the capture's entrypoint), so it covers the turn counters of a session's first prompt. A capture only shows first prompts; the rule for later prompts and tool-result continuations comes from the binary (step 3).

It also logs the native system blocks after billing and identity. The cloak sends only billing and identity, so review them for model-specific blocks that appeared or disappeared (the Fable 5.1 "# Reporting outcomes" block is gone by 2.1.337, for example).

Re-run until it passes. Then add a regression test with the captured values (see `claude_executor_cli_2337_test.go`), update fixtures that pin the old version (`grep -rln '2\.1\.<old>' internal`, including `testdata/` goldens whose `cc_version` fingerprint changes with the version), and run `go test ./internal/runtime/executor/...`. Native clients older than the baseline are no longer treated as plausible device profiles, so fixtures that model a "newer than baseline" client must move above the new version too.

## 3. Read the binary when the capture is not enough

The binary is a large Bun bundle with readable JS. Search for literals and dump around the byte offset, because regexes with long wildcards time out:

```bash
B=~/.local/share/claude/versions/<ver>
grep -a -b -o -F 'tool-provenance-2026-10-26' "$B"
dd if="$B" bs=1 skip=$((OFFSET-1500)) count=3000 2>/dev/null | tr -c '[:print:]' '.'
```

Useful anchors include `x-anthropic-billing-header: cc_version=` (billing fields and their conditions), `x-claude-code-request-class` and `x-claude-1p-request-class` (request classes and the query-source table that maps helpers to first-party classes), `==="human"?1:0` (how `cc_prompt_index`/`cc_turn_index` advance), and the beta header strings themselves.

A string that is still in the binary is not proof that the client sends it. Find the variable it is assigned to (for example `var qer=`), then every import and use of that name; in 2.1.337 the "# Reporting outcomes" text is only compared against when splitting system blocks and is never added to one.

## 4. Check against the real API before deploying

Run the new build as a second instance. Use copies of the config and the Claude auth file, a different `port` and `auth-dir`, and no `--local-model` (the embedded catalog can lag behind). Before starting it, check that the access token's expiry is more than the 4 h Claude refresh lead away, so the copy never rotates the refresh token the live instance depends on. Then send cloaked requests (for example with `User-Agent: opencode/...`) for each model through `/v1/chat/completions` and `/v1/messages`, including a streaming request and a tool-result turn.
