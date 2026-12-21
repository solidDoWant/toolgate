# How toolgate integrates with Google Antigravity

For: developers who work on the `toolgate` client commands, hooks, and plugin bundle for Google Antigravity (`agy`).

## Summary of findings

We tested `agy` 1.6.1 on Linux in a clean environment (`env -i`) on 2026-12-19. Each decision below comes directly from those test runs:

- Session correlation: PID-based correlation through `SessionStart` does not work. `agy` finishes MCP `initialize` and `tools/list` before it starts the `SessionStart` hook. It also shares one stdio MCP server process across subagents. `toolgate mcp` must omit `X-Toolgate-Session` and let the gateway assign `mcp.<Mcp-Session-Id>` at `initialize`.
- Workspace detection: `agy` starts a plugin stdio MCP server with its working directory set to `PLUGIN_ROOT`, not the user workspace. `agy` advertises MCP `roots` and answers `roots/list` with the workspace `file://` URIs. `toolgate mcp` must read `roots/list` to build `X-Toolgate-Workspace`. If `roots/list` is empty or unsupported, `toolgate mcp` can fall back to the process working directory.
- Dynamic tools, progress, and elicitation: `agy` responds to `notifications/tools/list_changed` by calling `tools/list` again within milliseconds. It sends `_meta.progressToken` on every `tools/call` and accepts `notifications/progress`. It advertises URL elicitation in `initialize` and answers `elicitation/create` with `{"action": "cancel"}` in `-p` mode.
- Hooks and transcripts: `SessionStart` and `Stop` receive camelCase JSON on standard input, including `conversationId` and `rootConversationId`. Subagents fire their own `SessionStart` and `Stop` hooks with their own `conversationId` and the parent ID in `rootConversationId`. `transcript_full.jsonl` records per-step model token counts, and it contains no title records.
- Plugin layout: `claude plugin validate --strict` and Claude Code marketplace installation accept `.antigravity-plugin/plugin.json`, `mcp_config.json`, and `hooks.json` inside `plugin/`. `agy plugin validate --json` exits 0 on that co-located directory, with two warnings for `.mcp.json` and `hooks/hooks.json`. A separate directory avoids those two warnings, but it forces duplicate skill files and makes repository-root `agy plugin install` depend on alphabetical directory order.
- Plugin installation targets: `agy plugin install` accepts local paths, `https://github.com/<owner>/<repo>` (bulk install from repository root), and `https://github.com/<owner>/<repo>/tree/<branch-or-tag>/<subdir>`. It rejects `github:<owner>/<repo>`, `<owner>/<repo>`, and `<plugin>@<owner>/<repo>`.
- Native OTLP export: When `ANTIGRAVITY_OTEL_ENABLED=true` is set, `agy` 1.6.1 exports OTLP traces and logs, including `antigravity.gen_ai.usage` log records with token counts. It sends no `/v1/metrics` requests and provides only static OTLP header variables, with no dynamic headers helper.

## Test environment and method

All runs used `agy` 1.6.1 and Claude Code 2.1.353 on the Linux agent VM. Every command ran under `env -i` with only `HOME`, `PATH`, and `USER` (plus `SSL_CERT_FILE` for HTTPS git clones). This kept variables from the outer agent session out of the test process.

For live runs, we placed a test plugin in an isolated workspace repository under `/tmp/agy-spike-test/ws/.agents/plugins/spike-plugin/` with `plugin.json`, `mcp_config.json`, and `hooks.json`. The probe MCP server logged its process tree, working directory, environment, and every JSON-RPC frame with microsecond timestamps. The probe hook script logged its process tree, environment, start and end timestamps, and raw standard input, then printed `{}`.

When we ran `agy -p` with an empty temporary `HOME` and no sign-in, `agy` printed an OAuth login prompt. It exited before starting any MCP server or hook. For this reason, live MCP and hook runs used the signed-in `HOME` with workspace-local `.agents/` files and left `~/.gemini/config/` untouched.

## Process tree and lifecycle

In both default `agy -p` and `agy --no-server -p`, `agy` ran an embedded language server inside a single `agy` process. `agy server status` reported `inactive` before and after both runs. Trying `agy --server -p` against a running `agy server` failed with `Error: --server is only supported for interactive local sessions`.

In a single-turn run, the `agy` process (PID `21744`) spawned the stdio MCP server (PID `21771`) as a direct child. It also spawned each hook script (`SessionStart` PID `21772`, `Stop` PID `21911`) as a direct child. The stdio MCP server received no `ANTIGRAVITY_CONVERSATION_ID` variable in its environment:

```text
HOME=/home/coder
LC_CTYPE=C.UTF-8
LD_LIBRARY_PATH=
PATH=...
PLUGIN_ROOT=/tmp/agy-spike-test/ws/.agents/plugins/spike-plugin
USER=coder
```

The `SessionStart` and `Stop` hooks received `ANTIGRAVITY_CONVERSATION_ID` and `PLUGIN_ROOT` in their environment. On `tools/call` only (not `initialize` or `tools/list`), `agy` passed conversation metadata inside `params._meta`:

```json
{
  "antigravity.google/artifacts_dir": "/home/coder/.gemini/antigravity-cli/brain/e1d27274-1b70-44fd-bef7-cbfadd2a0dc1",
  "antigravity.google/conversation_id": "e1d27274-1b70-44fd-bef7-cbfadd2a0dc1",
  "antigravity.google/root_conversation_id": "e1d27274-1b70-44fd-bef7-cbfadd2a0dc1",
  "progressToken": "b59abb23-4865-433e-b5db-a53dcdaefabf:4"
}
```

Two findings rule out PID-based session correlation (the file mechanism that toolgate uses in [Claude Code integration](claude-code-integration.md)):

1. `agy` starts the stdio MCP server and waits for `initialize` and `tools/list` to finish before it starts `SessionStart`. Our probe server slept for 2.0 seconds inside `initialize` (`...436.640` to `...438.640`). `SessionStart` started at `...438.677`, 36 milliseconds after `tools/list` returned. If `toolgate mcp` waits during `initialize` for a PID file from `SessionStart`, every startup hits its timeout.
2. `agy` reuses one stdio MCP server process across the parent conversation and all of its subagents. In a subagent run under `agy` PID `24849`, one MCP server process (PID `24905`) served the subagent `tools/call`. Meanwhile, `SessionStart` ran twice under PID `24849`: first for the parent (`6f72b890-...`) and then for the subagent (`a3d76d3a-...`). A file keyed by the `agy` PID gets overwritten by every subagent.

At shutdown, `agy` ran the final `Stop` hook and then closed the stdio MCP server's standard input (EOF) 35 to 45 milliseconds later.

Because `X-Toolgate-Session` is bound at `initialize` and `toolgate mcp` has no reliable conversation ID before `initialize` completes, `toolgate mcp` must omit `X-Toolgate-Session`. The gateway then creates a session named `mcp.<Mcp-Session-Id>` as described in [`SPEC.md`](../../SPEC.md).

## Working directory and MCP roots

When `agy` started a stdio MCP server from a plugin, the process working directory was the plugin folder (`PLUGIN_ROOT`). It was not the user workspace:

- Plugin server in `/tmp/agy-spike-test/ws/.agents/plugins/spike-plugin/mcp_config.json`: process working directory was `/tmp/agy-spike-test/ws/.agents/plugins/spike-plugin`.
- Workspace server in `/tmp/agy-spike-test/ws3/.agents/mcp_config.json`: process working directory was `/tmp/agy-spike-test/ws3`.

For a globally installed plugin under `~/.gemini/config/plugins/toolgate/`, the process working directory is `~/.gemini/config/plugins/toolgate`. `headers.Workspace` replaces `/` with `-` to match `^[A-Za-z0-9._-]{1,128}$`. Deriving `X-Toolgate-Workspace` from the process working directory alone therefore reports the same `<host>-toolgate` workspace for every project.

Instead, `agy` advertises `"roots": {"listChanged": true}` during handshake and answers `roots/list` with the active workspace paths. When our probe server sent `roots/list` right after `notifications/initialized`, `agy` answered in 1 millisecond:

- Single workspace (`/tmp/agy-spike-test/ws`):

```json
{"roots":[{"uri":"file:///tmp/agy-spike-test/ws"}]}
```

- Multi-directory workspace (`--add-dir /tmp/agy-spike-test/ws2`):

```json
{"roots":[{"uri":"file:///tmp/agy-spike-test/ws"},{"uri":"file:///tmp/agy-spike-test/ws2"}]}
```

In `internal/gateway/mcp.go`, the gateway binds `X-Toolgate-Workspace` to `Mcp-Session-Id` at `initialize`. If a later request on the same MCP session sends a different workspace header, the gateway returns `404`. Because `roots/list` runs after `notifications/initialized`, `toolgate mcp` must defer upstream `initialize` until `roots/list` completes, or reconnect upstream afterward. Deferring upstream `initialize` avoids a second session, but downstream `initialize` cannot forward the gateway `instructions` field. `toolgate mcp` must parse `roots[0].uri` with `url.Parse` instead of raw `file://` prefix stripping so percent-encoded paths decode properly. If the client does not advertise `roots` or returns an empty list, `toolgate mcp` can fall back to `os.Getwd()`.

## Protocol negotiation, notifications, and elicitation

On startup, `agy` 1.6.1 sends `server/discover` with protocol version `2026-07-28` first:

```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "server/discover",
  "params": {
    "_meta": {
      "io.modelcontextprotocol/clientCapabilities": {
        "elicitation": {"form": {}, "url": {}},
        "roots": {"listChanged": true}
      },
      "io.modelcontextprotocol/clientInfo": {"name": "antigravity-client", "version": "v1.0.0"},
      "io.modelcontextprotocol/protocolVersion": "2026-07-28"
    }
  }
}
```

Our server returned JSON-RPC error `-32601` (`method not found`). Within 1 millisecond, `agy` fell back to `initialize` with `protocolVersion: "2025-11-25"` and the same `clientInfo` and `capabilities`. This fits `toolgate mcp`, because MCP `2025-11-25` supports gateway-assigned `mcp.<Mcp-Session-Id>` sessions while `2026-07-28` requires `X-Toolgate-Session`.

We tested three runtime MCP features during a single `agy -p` turn:

1. `notifications/tools/list_changed`: our `spike_add_tool` handler registered a new tool named `spike_dynamic` and sent `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`. Two milliseconds later (`...382.469` to `...382.471`), `agy` sent a fresh `tools/list` request. In the next step, the model called `spike_dynamic` and received its result.
2. `notifications/progress`: `agy` included `_meta.progressToken` on every `tools/call` (for example `"eb4a142a-af56-4967-8460-51f574a233bc:14"`). Our `spike_progress` handler sent two `notifications/progress` messages with that token (`progress: 1` and `progress: 2`, `total: 2`), and the call completed cleanly.
3. URL elicitation: `agy` advertised `"elicitation": {"form": {}, "url": {}}` even in `-p` mode. When our `spike_elicit_url` handler sent `elicitation/create` with `"mode": "url"`, `agy` replied in under 1 millisecond with `{"jsonrpc":"2.0","id":2001,"result":{"action":"cancel"}}`. In headless `-p` mode, `agy` cancels URL elicitation cleanly instead of hanging.

We also tested `mcp_config.json` tool loading and timeout keys with `agy plugin validate --json` and a live run:

- `timeoutSeconds` (for example `660`) passes `agy plugin validate` with no warnings.
- Top-level `"eager": true` produces the warning `unknown field "eager" is ignored`.
- Per-tool `"tools": {"<tool>": {"eager": true}}` passes `agy plugin validate` with no warnings. Without it, `agy` caches tool schemas to `~/.gemini/antigravity-cli/mcp/<plugin>_<server>/<tool>.json` and the model spends a turn calling `read_file` before calling `call_mcp_tool`. With `"tools": {"spike_echo": {"eager": true}}`, the model called `mcp_spike-plugin_probe_spike_echo` directly on step 1 with no `read_file` turn.

## Stop hook payload and transcript schema

Every `SessionStart` and `Stop` hook receives camelCase JSON on standard input. A `Stop` hook payload from a root conversation in `agy` 1.6.1 contains these fields:

```json
{
  "artifactDirectoryPath": "/home/coder/.gemini/antigravity-cli/brain/6f72b890-f15e-43b8-8374-db1aa6310649",
  "continuationActive": false,
  "conversationId": "6f72b890-f15e-43b8-8374-db1aa6310649",
  "cwd": "/tmp/agy-spike-test/ws",
  "error": "",
  "executionNum": 0,
  "fullyIdle": true,
  "hookEventName": "Stop",
  "lastUserInput": "...",
  "modelName": "gemini-4-carbon-low",
  "rootConversationId": "6f72b890-f15e-43b8-8374-db1aa6310649",
  "terminationReason": "NO_TOOL_CALL",
  "transcriptPath": "/home/coder/.gemini/antigravity-cli/brain/6f72b890-f15e-43b8-8374-db1aa6310649/.system_generated/logs/transcript_full.jsonl",
  "workspacePaths": ["/tmp/agy-spike-test/ws"]
}
```

`SessionStart` receives the same common fields without `continuationActive`, `error`, `executionNum`, `fullyIdle`, and `terminationReason`. Notice that `cwd` in hook standard input is the user workspace path, even though the hook process itself starts inside the plugin directory.

When the parent conversation launched a subagent via `invoke_subagent`, hooks fired in this order:

1. Parent `SessionStart`: `conversationId` and `rootConversationId` both equal `6f72b890-...`.
2. Subagent `SessionStart`: `conversationId` is `a3d76d3a-...`, `rootConversationId` is `6f72b890-...`, and `lastUserInput` is `""`.
3. Parent `Stop` (while waiting for the subagent): `fullyIdle` is `false`, `terminationReason` is `NO_TOOL_CALL`.
4. Subagent `Stop`: `conversationId` is `a3d76d3a-...`, `rootConversationId` is `6f72b890-...`, `fullyIdle` is `true`, and `transcriptPath` points to the subagent's own `transcript_full.jsonl`.
5. Parent final `Stop`: `conversationId` is `6f72b890-...`, `rootConversationId` is `6f72b890-...`, and `fullyIdle` is `true`.

Hook standard input has no `parentConversationId` field (only `tools/call` `_meta` includes `antigravity.google/parent_conversation_id`).

`transcriptPath` points to `~/.gemini/antigravity-cli/brain/<conversationId>/.system_generated/logs/transcript_full.jsonl`, alongside a compact sibling file named `transcript.jsonl`. Each line is a JSON object describing one step:

| Field | Present on | Example |
|---|---|---|
| `step_index` | Every line | `1` |
| `source` | Every line | `USER_EXPLICIT`, `MODEL`, `SYSTEM` |
| `type` | Every line | `USER_INPUT`, `PLANNER_RESPONSE`, `GENERIC`, `SYSTEM_MESSAGE` |
| `status` | Every line | `DONE` |
| `created_at` | Every line | `2026-12-19T22:10:15Z` |
| `content` | Input, tool result, or assistant text | `echo: hello` |
| `model` | `PLANNER_RESPONSE` | `gemini-4-carbon-low` |
| `input_tokens` | `PLANNER_RESPONSE` | `11771` |
| `cache_read_tokens` | `PLANNER_RESPONSE` | `9570` |
| `output_tokens` | `PLANNER_RESPONSE` | `44` |
| `tool_calls` | `PLANNER_RESPONSE` with tool calls | `[{"name":"call_mcp_tool","args":{...}}]` |

Two differences from Claude Code transcripts matter for hooks:

- `PLANNER_RESPONSE` lines do not include a separate `thinking_tokens` field. In a run where `agy -p --output-format json` reported `output_tokens: 118` and `thinking_tokens: 72`, the `PLANNER_RESPONSE` lines summed to `output_tokens: 118` (`94 + 24`).
- Neither `transcript.jsonl` nor `transcript_full.jsonl` contains `ai-title` or `custom-title` records. Antigravity stores conversation titles and previews in the SQLite database `~/.gemini/antigravity-cli/conversation_summaries.db` (`conversation_summaries.title`, which stays empty in `-p` mode).

## Multi-tool plugin co-location

We copied `plugin/` to a temporary directory and added `.antigravity-plugin/plugin.json`, `mcp_config.json`, and `hooks.json`. The existing `.claude-plugin/plugin.json`, `.mcp.json`, `hooks/hooks.json`, and `skills/toolgate/SKILL.md` stayed in place. We compared that co-located layout against a separate `plugin-antigravity/` directory:

| Check | Co-located `plugin/` | Separate `plugin-antigravity/` |
|---|---|---|
| `claude plugin validate --strict` | Passes (exit 0), no new warnings | Passes (exit 0) on `plugin/` |
| `claude plugin marketplace add` + `install` | Passes (exit 0), 1 skill, 3 hooks, 1 MCP server | Passes (exit 0) on `plugin/` |
| `agy plugin validate --json` | Passes (exit 0), 0 errors, 2 warnings | Passes (exit 0), 0 errors, 0 warnings |
| `agy plugin validate --strict --json` | Fails (exit 1) on the 2 warnings | Passes (exit 0) |
| `agy plugin install <repo-root>` | Installs 1 native plugin (`source: "antigravity"`) | Installs `plugin/` (`claude-code`), then overwrites it with `plugin-antigravity/` (`antigravity`) |

The two `agy plugin validate` warnings on the co-located directory are specifically about Claude Code's files:

- `.mcp.json`: `never loaded: this is Claude Code's file name. Move the servers to mcp_config.json`
- `hooks/hooks.json`: `never loaded: plugin hooks are read only from hooks.json at the plugin root`

Co-locating in `plugin/` avoids duplicating `skills/toolgate/SKILL.md` and makes `agy plugin install https://github.com/solidDoWant/toolgate` install one native Antigravity plugin cleanly. With a separate directory, bulk installation from the repository root processes subdirectories in alphabetical order. It relies on `plugin-antigravity` sorting after `plugin` to overwrite the converted Claude Code copy. If toolgate co-locates the files in `plugin/`, CI can run `agy plugin validate --json plugin` and reject all errors plus any warning outside `.mcp.json` and `hooks/hooks.json`.

## Plugin install target formats

We ran `agy plugin install` in a clean `HOME` directory with `SSL_CERT_FILE` set to test how `agy` 1.6.1 parses repository, branch, tag, and subdirectory targets:

| Target | Result | Behavior |
|---|---|---|
| `/path/to/plugin` | Succeeds | Copies the local directory into `~/.gemini/config/plugins/<name>`. |
| `https://github.com/solidDoWant/toolgate` | Succeeds | Clones the default branch. Treats the root as a bulk plugins folder and installs `plugin/`. |
| `https://github.com/solidDoWant/toolgate.git` | Succeeds | Same as the URL without `.git`. |
| `https://github.com/solidDoWant/toolgate/tree/master/plugin` | Succeeds | Clones branch `master` and installs only the `plugin/` subdirectory. |
| `https://github.com/solidDoWant/toolgate/tree/0.4.15/plugin` | Succeeds | Clones git tag `0.4.15` and installs only the `plugin/` subdirectory. |
| `https://github.com/solidDoWant/toolgate/tree/v0.4.15/plugin` | Fails | Passes `v0.4.15` to `git clone --branch`. Fails because that tag does not exist (`Remote branch v0.4.15 not found`). |
| `github:solidDoWant/toolgate` | Fails | Rejected before network access: `install target must be a directory`. |
| `solidDoWant/toolgate` | Fails | Rejected before network access: `install target must be a directory`. |
| `toolgate@solidDoWant/toolgate` | Fails | Rejected before network access: `install target must be a directory`. |

When the target directory has only `.claude-plugin/plugin.json` (no `.antigravity-plugin/plugin.json` or `plugin.json`), `agy plugin install` converts it (`"source": "claude-code"`). That conversion drops `headersHelper`, leaves `${user_config.gateway_url}/mcp` unresolved in `mcp_config.json`, skips `SessionEnd`, and keeps Claude Code's hook commands. When `.antigravity-plugin/plugin.json` is present, `agy plugin install` skips conversion and installs the native `mcp_config.json` and `hooks.json` unchanged (`"source": "antigravity"`).

## Native OTLP export

We started a local HTTP listener on `127.0.0.1` and ran `agy --no-server -p` under `env -i` with OpenTelemetry variables:

1. Standard `OTEL_EXPORTER_OTLP_*` variables alone (`ENDPOINT`, `PROTOCOL=http/json`, `OTEL_TRACES_EXPORTER=otlp`, `OTEL_METRICS_EXPORTER=otlp`, `OTEL_LOGS_EXPORTER=otlp`) produced zero HTTP requests.
2. Adding `ANTIGRAVITY_OTEL_ENABLED=true` enabled OTLP export from the language server. With that flag set, `agy` honored standard `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_PROTOCOL` (`http/protobuf` and `http/json`), and `OTEL_EXPORTER_OTLP_HEADERS`. It also honored `ANTIGRAVITY_OTEL_EXPORTER_OTLP_*` overrides (`ENDPOINT`, `PROTOCOL`, `HEADERS`, `INSECURE`).
3. Every run sent `POST /v1/traces` and `POST /v1/logs` only. No run sent `POST /v1/metrics`.

Resource attributes identified the client as `service.name: antigravity`, `service.version: 1.6.1`, `antigravity.ide.name: antigravity`, and `antigravity.surface: cli`. On `/v1/logs`, each model call emitted an `antigravity.gen_ai.usage` record with these attributes:

```text
event.name = antigravity.gen_ai.usage
gen_ai.conversation.id = <conversation UUID>
gen_ai.provider.name = ...
gen_ai.request.model = ...
gen_ai.response.model = gemini-4-carbon
gen_ai.usage.input_tokens = 11768
gen_ai.usage.output_tokens = 2
gen_ai.usage.cache_read.input_tokens = 0
gen_ai.usage.cache_creation.input_tokens = 0
antigravity.usage.response_output_tokens = 2
antigravity.usage.thinking_output_tokens = 0
gen_ai.server.time_to_first_token_ms = 1752
```

Other emitted log records were `antigravity.step.completed`, `antigravity.hook`, and `antigravity.execution.completed`. `agy` 1.6.1 has no dynamic OTLP headers helper comparable to Claude Code's `otelHeadersHelper`. Static `OTEL_EXPORTER_OTLP_HEADERS` or `ANTIGRAVITY_OTEL_EXPORTER_OTLP_HEADERS` values cannot refresh short-lived OIDC access tokens or workspace key assertions on their own.

## What the test did not cover

- Interactive `agy` TUI sessions, `agy server` shared daemon sessions, Antigravity App, and Antigravity IDE extensions. We tested non-interactive `agy -p` only.
- Interactive URL elicitation prompts (the `-p` run showed only the headless cancel response).
- Multi-turn `agy --conversation <id>` resume and whether `agy` restarts or reuses the stdio MCP server across interactive workspace switches.
- macOS and Windows. All runs used Linux only.
