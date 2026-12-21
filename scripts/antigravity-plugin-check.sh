#!/usr/bin/env bash
# Checks the Antigravity plugin (`make plugin-check`):
# `agy plugin validate --json` on the plugin directory (failing on any error
# or unexpected warning outside known co-located Claude Code files), then an
# install into a throwaway config directory, and checks that the installed
# plugin exposes the toolgate MCP server, SessionStart hook, and skill.
# Needs the `agy` and `jq` CLIs on PATH (CI installs a pinned version of `agy`).
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

plugin_dir="${1:-plugin}"

if ! command -v agy >/dev/null; then
	echo "antigravity-plugin-check: the agy CLI is not on PATH" >&2
	exit 1
fi
if ! command -v jq >/dev/null; then
	echo "antigravity-plugin-check: jq is not on PATH" >&2
	exit 1
fi

# A throwaway HOME and XDG_CONFIG_HOME: no sign-in, no other plugins.
config_dir="$(mktemp -d)"
trap 'rm -rf "$config_dir"' EXIT

# agy plugin validate checks that commands referenced by mcp_config.json exist on PATH.
# Provide a throwaway toolgate stub so clean CI environments pass while any typo in
# mcp_config.json (a command other than toolgate) still fails validation.
stub_bin="$config_dir/bin"
mkdir -p "$stub_bin"
printf '#!/usr/bin/env sh\nexit 0\n' >"$stub_bin/toolgate"
chmod +x "$stub_bin/toolgate"

failed=""
fail() {
	echo "antigravity-plugin-check: $*" >&2
	failed="$failed
  $*"
}

# Run validation and capture stdout and stderr separately so JSON findings remain parseable on error.
validate_rc=0
validate_err="$config_dir/validate.err"
validate_out="$(PATH="$PATH:$stub_bin" agy plugin validate --json "$plugin_dir" 2>"$validate_err")" || validate_rc=$?

if jq -e 'type == "object"' <<<"$validate_out" >/dev/null 2>&1; then
	# Every error fails; warnings are allowed only for the expected "never loaded:" findings on co-located Claude Code files.
	while IFS= read -r finding; do
		[[ -n "$finding" ]] || continue
		fail "$finding"
	done < <(
		jq -r '
			.findings[]? |
			if .severity == "error" then
				"validation error in \(.file // "<unknown>"): \(.message)"
			elif .severity == "warning" and (
				((.file == ".mcp.json" or .file == "hooks/hooks.json") and ((.message // "") | startswith("never loaded:"))) | not
			) then
				"unexpected validation warning in \(.file // "<unknown>"): \(.message)"
			else
				empty
			end
		' <<<"$validate_out"
	)

	if [[ "$validate_rc" -ne 0 && -z "$failed" ]]; then
		fail "agy plugin validate --json exited $validate_rc"
	fi

	manifest="$(jq -r '.manifest // ""' <<<"$validate_out")"
	[[ "$manifest" == ".antigravity-plugin/plugin.json" ]] ||
		fail "validated manifest is '$manifest', want '.antigravity-plugin/plugin.json'"

	for pair in "mcpServers:1" "hooks:1" "skills:1"; do
		key="${pair%%:*}"
		want="${pair#*:}"
		got="$(jq -r --arg k "$key" '.components[$k] // 0' <<<"$validate_out")"
		[[ "$got" == "$want" ]] ||
			fail "validated component count for '$key' is '$got', want '$want'"
	done
else
	fail "agy plugin validate --json did not return valid JSON (exit $validate_rc): $validate_out $(cat "$validate_err")"
fi

# Only attempt install when validation found no errors.
if [[ -z "$failed" ]]; then
	if ! HOME="$config_dir" XDG_CONFIG_HOME="$config_dir/.config" agy plugin install "$plugin_dir"; then
		fail "agy plugin install failed for $plugin_dir"
	else
		installed="$(HOME="$config_dir" XDG_CONFIG_HOME="$config_dir/.config" agy plugin list --json)"
		entry="$(jq -c '.[] | select(.name == "toolgate")' <<<"$installed")"
		if [[ -z "$entry" ]]; then
			fail "installed plugin 'toolgate' not found in agy plugin list --json"
		else
			[[ "$(jq -r '.enabled' <<<"$entry")" == "true" ]] ||
				fail "installed plugin 'toolgate' is not enabled"
			[[ "$(jq -r '.source' <<<"$entry")" == "antigravity" ]] ||
				fail "installed plugin 'toolgate' source is '$(jq -r '.source' <<<"$entry")', want 'antigravity'"
			[[ "$(jq -r '.mcpServers | join(",")' <<<"$entry")" == "gw" ]] ||
				fail "installed mcpServers are '$(jq -r '.mcpServers | join(",")' <<<"$entry")', want 'gw'"
			[[ "$(jq -r '.hooks | join(",")' <<<"$entry")" == "toolgate" ]] ||
				fail "installed hooks are '$(jq -r '.hooks | join(",")' <<<"$entry")', want 'toolgate'"
			[[ "$(jq -r '.skills | join(",")' <<<"$entry")" == "toolgate" ]] ||
				fail "installed skills are '$(jq -r '.skills | join(",")' <<<"$entry")', want 'toolgate'"

			install_path="$(jq -r '.path' <<<"$entry")"
			mcp_cmd="$(jq -r '.mcpServers.gw.command // ""' "$install_path/mcp_config.json")"
			mcp_args="$(jq -r '.mcpServers.gw.args // [] | join(" ")' "$install_path/mcp_config.json")"
			[[ "$mcp_cmd" == "toolgate" && "$mcp_args" == "mcp" ]] ||
				fail "installed MCP server gw command is '$mcp_cmd $mcp_args', want 'toolgate mcp'"

			hook_cmd="$(jq -r '.toolgate.SessionStart[]? | select(.type == "command") | .command' "$install_path/hooks.json")"
			[[ "$hook_cmd" == "toolgate hook session-start --client antigravity" ]] ||
				fail "installed SessionStart hook command is '$hook_cmd', want 'toolgate hook session-start --client antigravity'"

			skill="$install_path/skills/toolgate/SKILL.md"
			[[ -f "$skill" ]] || fail "installed skill file is missing at $skill"
		fi
	fi
fi

if [[ -n "$failed" ]]; then
	echo "antigravity-plugin-check failed:$failed" >&2
	exit 1
fi
echo "antigravity-plugin-check: ok"
