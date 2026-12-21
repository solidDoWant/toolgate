package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/solidDoWant/toolgate/internal/client/headers"
	"github.com/solidDoWant/toolgate/internal/client/login"
	"github.com/solidDoWant/toolgate/internal/client/settingssync"
	"github.com/solidDoWant/toolgate/internal/client/spiffe"
	"github.com/solidDoWant/toolgate/internal/client/tokencommand"
	"github.com/solidDoWant/toolgate/internal/client/tokenstore"
	"github.com/solidDoWant/toolgate/internal/settings"
)

const (
	// signedOutContext is the context the hook gives Claude Code when the
	// user is not signed in.
	signedOutContext = "toolgate: you are not signed in, so the toolgate MCP servers are not available. Run `toolgate login` in a terminal, then restart Claude Code."

	// antigravitySignedOutContext is the context the hook gives Antigravity
	// when the user is not signed in.
	antigravitySignedOutContext = "toolgate: you are not signed in, so the toolgate MCP servers are not available. Run `toolgate login` in a terminal, then restart Antigravity."

	// maxHookInputBytes bounds the hook input read from standard input.
	maxHookInputBytes = 64 << 10
	// maxSettingsResponseBytes bounds the gateway's settings response.
	maxSettingsResponseBytes = 4 << 20
	// hookTimeout bounds the network calls of the hook.
	hookTimeout = 20 * time.Second
	// claudePIDEnv names the Claude Code process for its hooks.
	claudePIDEnv = "CLAUDE_PID"
)

// hookInput is the part of the SessionStart hook input the hook reads.
type hookInput struct {
	SessionID string `json:"session_id"`
}

// hookOutput is the SessionStart hook's answer to Claude Code.
type hookOutput struct {
	HookSpecificOutput struct {
		HookEventName     string `json:"hookEventName"`
		AdditionalContext string `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

// antigravityHookOutput is the strict camelCase protojson answer expected by
// Antigravity's SessionStart hook.
type antigravityHookOutput struct {
	InjectSteps []antigravityInjectStep `json:"injectSteps,omitempty"`
}

type antigravityInjectStep struct {
	SystemMessage *antigravitySystemMessage `json:"systemMessage,omitempty"`
}

type antigravitySystemMessage struct {
	SystemMessage string `json:"systemMessage"`
}

// hook runs `toolgate hook <event>`.
func hook(getenv func(string) string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "stop" || args[0] == "session-end") {
		// These hooks print nothing and always exit 0: a Stop hook's output
		// could stop Claude Code from finishing its turn, and a title must
		// never change the session.
		ctx, cancel := context.WithTimeout(context.Background(), titleHookTimeout)
		defer cancel()

		sendSessionTitle(ctx, getenv, stdin, time.Now())

		return 0
	}

	if len(args) < 1 || args[0] != "session-start" {
		_, _ = fmt.Fprintln(stderr, "Usage: toolgate hook session-start [--client claude|antigravity]|stop|session-end")

		return 2
	}

	flags := flag.NewFlagSet("hook session-start", flag.ContinueOnError)
	flags.SetOutput(stderr)

	clientFlag := flags.String("client", "claude", "client format: claude or antigravity")

	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}

	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "toolgate hook session-start: unexpected argument %q\n", flags.Arg(0))

		return 2
	}

	clientName := strings.ToLower(strings.TrimSpace(*clientFlag))
	if clientName != "claude" && clientName != "antigravity" {
		_, _ = fmt.Fprintf(stderr, "toolgate hook session-start: unsupported client %q (expected claude or antigravity)\n", *clientFlag)

		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), hookTimeout)
	defer cancel()

	if clientName == "antigravity" {
		// Antigravity parses stdout strictly as camelCase protojson and
		// expects {} when healthy or injectSteps when reporting a problem.
		message := antigravitySessionStart(ctx, getenv)

		var output antigravityHookOutput
		if message != "" {
			output.InjectSteps = []antigravityInjectStep{
				{SystemMessage: &antigravitySystemMessage{SystemMessage: message}},
			}
		}

		if err := json.NewEncoder(stdout).Encode(output); err != nil {
			_, _ = fmt.Fprintf(stderr, "toolgate hook: %v\n", err)
		}

		return 0
	}

	// The hook never blocks the session: every problem becomes context for
	// the session, and the exit code is 0.
	message := sessionStart(ctx, getenv, stdin)

	var output hookOutput

	output.HookSpecificOutput.HookEventName = "SessionStart"
	output.HookSpecificOutput.AdditionalContext = message

	if err := json.NewEncoder(stdout).Encode(output); err != nil {
		_, _ = fmt.Fprintf(stderr, "toolgate hook: %v\n", err)
	}

	return 0
}

// antigravitySessionStart checks attestation and user credentials without
// writing a PID session file or modifying ~/.claude/settings.json or
// ~/.gemini/config/config.json. It returns an empty string when healthy.
func antigravitySessionStart(ctx context.Context, getenv func(string) string) string {
	if _, err := attestationSource(getenv).Token(ctx); err != nil {
		return "toolgate: the attestation failed (" + err.Error() + ")."
	}

	if source := tokenCommandSource(getenv); source.Command != "" {
		if _, err := tokenCommandGateway(ctx, getenv, source); err != nil {
			return "toolgate: the token command failed (" + err.Error() + ")."
		}

		return ""
	}

	if socket := spiffe.Socket(getenv); socket != "" {
		if _, err := spiffeGateway(ctx, getenv, socket); err != nil {
			return "toolgate: the SPIFFE sign-in failed (" + err.Error() + ")."
		}

		return ""
	}

	dir, err := configDir(getenv)
	if err != nil {
		return "toolgate: " + err.Error()
	}

	clientSettings, err := login.LoadSettings(dir)
	if err == nil {
		_, err = headers.AccessToken(ctx, nil, clientSettings, tokenStoreFor(dir, clientSettings))
		if err == nil {
			return ""
		}
	}

	if errors.Is(err, login.ErrNotSignedIn) || errors.Is(err, tokenstore.ErrNotFound) {
		return antigravitySignedOutContext
	}

	return "toolgate: sign-in failed (" + err.Error() + "). Run `toolgate login` in a terminal, then restart Antigravity."
}

// sessionStart writes the session file, then syncs the settings, and returns
// the context to give the session.
func sessionStart(ctx context.Context, getenv func(string) string, stdin io.Reader) string {
	var notes []string

	// The session file comes first: `toolgate headers` runs at the same time
	// and waits for it.
	if err := writeSessionFile(getenv, stdin); err != nil {
		notes = append(notes, "toolgate: the session could not be recorded, so the toolgate MCP servers may not connect: "+err.Error())
	}

	// A failed attestation sends nothing: the request would change the
	// session's attestation.
	attested, err := attestationSource(getenv).Token(ctx)
	if err != nil {
		return strings.Join(append(notes, "toolgate: the attestation failed, so the settings profile was not fetched ("+err.Error()+")."), "\n")
	}

	if source := tokenCommandSource(getenv); source.Command != "" {
		return strings.Join(append(notes, tokenCommandSettingsNotes(ctx, getenv, source, attested)...), "\n")
	}

	if socket := spiffe.Socket(getenv); socket != "" {
		return strings.Join(append(notes, spiffeSettingsNotes(ctx, getenv, socket, attested)...), "\n")
	}

	dir, err := configDir(getenv)
	if err != nil {
		return strings.Join(append(notes, "toolgate: "+err.Error()), "\n")
	}

	clientSettings, err := login.LoadSettings(dir)
	if err == nil {
		var accessToken string

		accessToken, err = headers.AccessToken(ctx, nil, clientSettings, tokenStoreFor(dir, clientSettings))
		if err == nil {
			notes = append(notes, syncSettings(ctx, getenv, clientSettings.Gateway, accessToken, attested, dir)...)

			return strings.Join(notes, "\n")
		}
	}

	if errors.Is(err, login.ErrNotSignedIn) || errors.Is(err, tokenstore.ErrNotFound) {
		return strings.Join(append(notes, signedOutContext), "\n")
	}

	return strings.Join(append(notes, "toolgate: sign-in failed ("+err.Error()+"). Run `toolgate login` in a terminal, then restart Claude Code."), "\n")
}

// spiffeSettingsNotes syncs the settings with a JWT-SVID. It never falls
// back to the stored sign-in.
func spiffeSettingsNotes(ctx context.Context, getenv func(string) string, socket, attested string) []string {
	access, err := spiffeGateway(ctx, getenv, socket)
	if err != nil {
		return []string{"toolgate: the SPIFFE sign-in failed (" + err.Error() + ")."}
	}

	dir, err := configDir(getenv)
	if err != nil {
		return []string{"toolgate: " + err.Error()}
	}

	return syncSettings(ctx, getenv, access.gateway, access.accessToken, attested, dir)
}

// tokenCommandSettingsNotes syncs the settings with the token from
// TOOLGATE_TOKEN_COMMAND. It never falls back to the stored sign-in.
func tokenCommandSettingsNotes(ctx context.Context, getenv func(string) string, source tokencommand.Source, attested string) []string {
	access, err := tokenCommandGateway(ctx, getenv, source)
	if err != nil {
		return []string{"toolgate: the token command failed (" + err.Error() + ")."}
	}

	dir, err := configDir(getenv)
	if err != nil {
		return []string{"toolgate: " + err.Error()}
	}

	return syncSettings(ctx, getenv, access.gateway, access.accessToken, attested, dir)
}

// writeSessionFile writes the session ID from the hook input to the session
// file of the Claude Code process.
func writeSessionFile(getenv func(string) string, stdin io.Reader) error {
	content, err := io.ReadAll(io.LimitReader(stdin, maxHookInputBytes))
	if err != nil {
		return fmt.Errorf("read the hook input: %w", err)
	}

	var input hookInput
	if err := json.Unmarshal(content, &input); err != nil {
		return fmt.Errorf("read the hook input: %w", err)
	}

	if input.SessionID == "" {
		input.SessionID = getenv("CLAUDE_CODE_SESSION_ID")
	}

	if input.SessionID == "" {
		return errors.New("the hook input has no session ID")
	}

	pid := os.Getppid()
	if value, err := strconv.Atoi(getenv(claudePIDEnv)); err == nil && value > 0 {
		pid = value
	}

	return headers.WriteSessionFile(getenv, pid, input.SessionID)
}

// syncSettings fetches the merged settings profile and merges it into
// ~/.claude/settings.json. It returns the notes for the session.
func syncSettings(ctx context.Context, getenv func(string) string, gateway, accessToken, attested, dir string) []string {
	profile, err := fetchSettings(ctx, gateway, accessToken, attested)
	if errors.Is(err, errUnauthorized) {
		if token, refreshErr := refreshedToken(ctx, getenv); refreshErr == nil {
			profile, err = fetchSettings(ctx, gateway, token, attested)
		}
	}

	if err != nil {
		return []string{"toolgate: the settings profile could not be fetched: " + err.Error()}
	}

	home, err := tokenstore.HomeDir(getenv)
	if err != nil {
		return []string{"toolgate: " + err.Error()}
	}

	result, err := settingssync.Sync(
		filepath.Join(home, ".claude", "settings.json"),
		filepath.Join(dir, settingssync.OwnedFileName),
		profile,
	)
	if err != nil {
		return []string{"toolgate: the settings profile could not be applied: " + err.Error()}
	}

	notes := []string{}
	if len(result.UserChanged) > 0 {
		notes = append(notes, "toolgate: these settings were changed by hand, so the settings profile did not change them: "+strings.Join(result.UserChanged, ", ")+".")
	}

	return notes
}

func fetchSettings(ctx context.Context, gateway, accessToken, attested string) (map[string]json.RawMessage, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(gateway, "/")+settings.Path, nil)
	if err != nil {
		return nil, err
	}

	setCredentials(request.Header, accessToken, attested)

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()

	// A gateway from before the route existed has no profile to give.
	if response.StatusCode == http.StatusNotFound {
		return map[string]json.RawMessage{}, nil
	}

	if response.StatusCode != http.StatusOK {
		err := fmt.Errorf("the gateway answered %s", response.Status)
		if response.StatusCode == http.StatusUnauthorized {
			err = errors.Join(errUnauthorized, err)
		}

		return nil, err
	}

	content, err := io.ReadAll(io.LimitReader(response.Body, maxSettingsResponseBytes+1))
	if err != nil {
		return nil, err
	}

	if len(content) > maxSettingsResponseBytes {
		return nil, errors.New("the settings profile is too large")
	}

	profile := map[string]json.RawMessage{}
	if err := json.Unmarshal(content, &profile); err != nil {
		return nil, fmt.Errorf("the gateway sent an invalid settings profile: %w", err)
	}

	return profile, nil
}
