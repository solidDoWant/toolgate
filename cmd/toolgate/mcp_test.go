package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/solidDoWant/toolgate/internal/client/login"
	"github.com/solidDoWant/toolgate/internal/client/spiffe"
)

func TestResolveMCPGatewayURL(t *testing.T) {
	t.Parallel()

	t.Run("flag overrides env and config", func(t *testing.T) {
		t.Parallel()

		env := testEnv{}
		isolateUserConfig(t, env)
		env.set(spiffe.GatewayEnv, "https://env.example.com")

		dir, err := configDir(env.get)
		require.NoError(t, err)
		require.NoError(t, login.SaveSettings(dir, login.Settings{Gateway: "https://config.example.com"}))

		got, err := resolveMCPGatewayURL(env.get, "https://flag.example.com")
		require.NoError(t, err)
		assert.Equal(t, "https://flag.example.com", got)
	})

	t.Run("env overrides config", func(t *testing.T) {
		t.Parallel()

		env := testEnv{}
		isolateUserConfig(t, env)
		env.set(spiffe.GatewayEnv, "https://env.example.com")

		dir, err := configDir(env.get)
		require.NoError(t, err)
		require.NoError(t, login.SaveSettings(dir, login.Settings{Gateway: "https://config.example.com"}))

		got, err := resolveMCPGatewayURL(env.get, "")
		require.NoError(t, err)
		assert.Equal(t, "https://env.example.com", got)
	})

	t.Run("falls back to config.json", func(t *testing.T) {
		t.Parallel()

		env := testEnv{}
		isolateUserConfig(t, env)

		dir, err := configDir(env.get)
		require.NoError(t, err)
		require.NoError(t, login.SaveSettings(dir, login.Settings{Gateway: "https://config.example.com"}))

		got, err := resolveMCPGatewayURL(env.get, "")
		require.NoError(t, err)
		assert.Equal(t, "https://config.example.com", got)
	})

	t.Run("returns error when unset", func(t *testing.T) {
		t.Parallel()

		env := testEnv{}
		isolateUserConfig(t, env)

		_, err := resolveMCPGatewayURL(env.get, "")
		require.ErrorContains(t, err, "no gateway URL")
	})
}

func TestRunMCPRejectsInvalidArguments(t *testing.T) {
	t.Parallel()

	env := testEnv{}
	isolateUserConfig(t, env)

	var stdout, stderr strings.Builder

	code := run(env.get, []string{"mcp", "unexpected"}, &stdout, &stderr)
	assert.Equal(t, 2, code)
	assert.Empty(t, stdout.String())
	assert.Contains(t, stderr.String(), "unexpected argument")
}

func TestCLICredentialProviderCachesAndRefreshes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	counterFile := filepath.Join(dir, "count")
	script := filepath.Join(dir, "token.sh")
	scriptBody := "#!/bin/sh\n" +
		"n=$(cat " + counterFile + " 2>/dev/null || echo 0)\n" +
		"n=$((n + 1))\n" +
		"echo $n > " + counterFile + "\n" +
		"echo tok-$n\n"

	require.NoError(t, os.WriteFile(script, []byte(scriptBody), 0o700))

	env := testEnv{}
	isolateUserConfig(t, env)
	env.set("TOOLGATE_TOKEN_COMMAND", script)
	env.set("TOOLGATE_TOOL_SEARCH", "on")

	var stderr strings.Builder

	provider := &cliCredentialProvider{
		getenv:            env.get,
		stderr:            &stderr,
		explicitWorkspace: "ws-1",
		sessionID:         "",
		toolSearch:        toolSearchMode(env.get("TOOLGATE_TOOL_SEARCH")),
	}

	first, err := provider.Credentials(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "tok-1", first.AccessToken)
	assert.Equal(t, "ws-1", first.Workspace)
	assert.Empty(t, first.Session)
	assert.Equal(t, "on", first.ToolSearch)

	second, err := provider.Credentials(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "tok-1", second.AccessToken, "Credentials should reuse cached token")

	refreshed, err := provider.Refresh(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "tok-2", refreshed.AccessToken, "Refresh should invalidate cache and fetch a new token")
}
