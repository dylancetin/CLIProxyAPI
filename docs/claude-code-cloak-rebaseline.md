# Re-baselining the Claude Code cloak

Cloaked Claude requests (any caller that is not a confirmed native Claude Code client) are rewritten to look like one pinned Claude Code release. When Anthropic stops accepting that release, requests fail with errors like:

```
Claude Code 2.1.280 does not support this model; version 2.1.290 or newer is required.
```

Re-baseline to a current release with the steps below. The 2.1.321 → 2.1.337 bump (`fix(claude): bump Claude Code CLI fingerprint baseline to 2.1.337`) and the 2.1.337 → 2.1.354 bump (`fix(claude): bump Claude Code cloak baseline to 2.1.354`) are worked examples.

## 1. Capture the new release

Install or update Claude Code, then run:

```bash
go run ./cmd/capture_claude_code            # uses `claude` on PATH
go run ./cmd/capture_claude_code --claude ~/.local/share/claude/versions/<ver> --out /tmp/cc-<ver>
```

Nothing reaches Anthropic. The tool runs a throwaway CA and a local HTTPS proxy, and starts Claude Code with a cleared environment, a temporary config directory, and placeholder OAuth credentials. It captures the interactive `cli` entrypoint, which the cloak imitates, and `sdk-cli` for every model in `--models`. The output is `requests.json` (headers in wire order and casing, full bodies) and `summary.md`.

Limitation: GrowthBook and bootstrap calls get a 404, so server-driven behavior (for example `fallbacks`, or flag-gated betas and prompt blocks) falls back to client defaults. Missing behavior is not proof that the client dropped it. Check the binary first (step 4).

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

The billing check runs the real cloaking path (`applyCloaking` with a fresh continuity state and the capture's entrypoint), so it covers the turn counters of a session's first prompt. A capture only shows first prompts; the rule for later prompts and tool-result continuations comes from the binary or a multi-turn capture (step 4).

It also logs the native system blocks after billing and identity. The cloak sends only billing and identity, so review them for model-specific blocks that appeared or disappeared (the Fable 5.1 "# Reporting outcomes" block is gone by 2.1.337, for example).

Re-run until it passes. Then add a regression test with the captured values (see `claude_executor_cli_2354_test.go`), update fixtures that pin the old version (`grep -rln '2\.1\.<old>' internal`, including `testdata/` goldens whose `cc_version` fingerprint changes with the version), and run `go test ./internal/runtime/executor/...`. Native clients older than the baseline are no longer treated as plausible device profiles, so fixtures that model a "newer than baseline" client must move above the new version too.

## 3. Check the TLS ClientHello

The HTTP capture does not show the TLS handshake, and a new Bun release can change it (Bun 1.5.0 in 2.1.354 prepended ML-DSA-65/87/44 to `signature_algorithms`). Check the Bun version with `grep -a -o -m1 'Bun v1\.[0-9]*\.[0-9]*' <binary>`. If it changed, capture a raw ClientHello: listen on a local TCP port that saves the first TLS record and closes, then run `env -i HOME=<tmp> PATH=/usr/bin:/bin CLAUDE_CONFIG_DIR=<tmp> ANTHROPIC_API_KEY=sk-ant-x ANTHROPIC_BASE_URL=https://localhost:<port> <binary> -p hi`. Compare its ciphers, extensions, groups and signature algorithms with `claudeCodeTLSClientHelloSpec` (`helps/utls_client.go`) and `claudeOAuthTLSClientHelloSpec` (`internal/auth/claude/utls_transport.go`). The SNI is `localhost` (9 bytes) instead of `api.anthropic.com` (17), so the pinned `ClientHelloLength` is the captured record length minus 9, plus 8.

## 4. Read the binary when the capture is not enough

Since about 2.1.346 the binary ships compiled bytecode instead of readable JS. String literals are still in a constant pool, so you can see which billing fields and headers exist, but not the code that decides when they are sent. For behavior beyond a session's first prompt (turn counters, tool-result continuations), capture a real multi-turn session instead: answer `/v1/messages` with a valid SSE stream (a `Read` tool call for one prompt, plain text otherwise) and drive the cli entrypoint through a pty with three prompts, and sdk-cli with `-p --input-format stream-json --output-format stream-json --verbose`. In 2.1.354 this showed cli 1/1, 2/2 (and 2/2 again for the tool-result continuation, same `cc_prompt_id`), 3/3, and sdk-cli 0/1, 0/2, 0/2, 0/3, with no `cc_prev_*` fields.

Older builds were a Bun bundle with readable JS. Search for literals and dump around the byte offset, because regexes with long wildcards time out:

```bash
B=~/.local/share/claude/versions/<ver>
grep -a -b -o -F 'tool-provenance-2026-10-26' "$B"
dd if="$B" bs=1 skip=$((OFFSET-1500)) count=3000 2>/dev/null | tr -c '[:print:]' '.'
```

Useful anchors include `x-anthropic-billing-header: cc_version=` (billing fields and their conditions), `x-claude-code-request-class` and `x-claude-1p-request-class` (request classes and the query-source table that maps helpers to first-party classes), `==="human"?1:0` (how `cc_prompt_index`/`cc_turn_index` advance), and the beta header strings themselves.

A string that is still in the binary is not proof that the client sends it. Find the variable it is assigned to (for example `var qer=`), then every import and use of that name; in 2.1.337 the "# Reporting outcomes" text is only compared against when splitting system blocks and is never added to one.

## 5. Check against the real API before deploying

Run the new build as a second instance. Use copies of the config and the Claude auth file, a different `port` and `auth-dir`, and no `--local-model` (the embedded catalog can lag behind). Before starting it, check that the access token's expiry is more than the 4 h Claude refresh lead away, so the copy never rotates the refresh token the live instance depends on. Then send cloaked requests (for example with `User-Agent: opencode/...`) for each model through `/v1/chat/completions` and `/v1/messages`, including a streaming request and a tool-result turn.
