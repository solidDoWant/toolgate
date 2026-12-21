# Settings profiles

For: admins who give Claude Code or Google Antigravity CLI configuration to their users.

A `SettingsProfile` holds a part of a client `settings.json` file and a selector. The selector says which users get the profile. When a Claude Code session starts, the toolgate plugin gets the matching profiles from `GET /api/v1/settings` and writes them into `~/.claude/settings.json`. When a Google Antigravity CLI session starts, the toolgate plugin gets the matching profiles from `GET /api/v1/settings?client=antigravity` and writes them into `~/.gemini/antigravity-cli/settings.json`.

```yaml
apiVersion: toolgate.soliddowant.dev/v1alpha1
kind: SettingsProfile
metadata:
  name: dev
spec:
  client: claude-code
  selector:
    groups: [dev]
  settings:
    env:
      HTTPS_PROXY: http://proxy.example.com:3128
    permissions:
      deny: ["Bash(rm -rf:*)"]
```

## Target a client

Set `spec.client` to `claude-code` or `antigravity`. If you omit `spec.client`, it defaults to `claude-code`.

- `claude-code` profiles serve Claude Code and write to `~/.claude/settings.json`. They can set keys such as `permissions`, `env`, and `hooks`.
- `antigravity` profiles serve Google Antigravity CLI and write to `~/.gemini/antigravity-cli/settings.json`. They can set Antigravity CLI keys such as `verbosity`, `usageIndicators`, `altScreenMode`, and `showTips`.

The gateway keeps the two client types separate. A Claude Code request never receives an `antigravity` profile, and an Antigravity request never receives a `claude-code` profile. If a profile has an unsupported `spec.client`, Kubernetes refuses it when you apply it, and the gateway skips it with a warning if it already exists.

Antigravity does not load hooks from `settings.json`. It loads hooks only from `hooks.json`.

```yaml
apiVersion: toolgate.soliddowant.dev/v1alpha1
kind: SettingsProfile
metadata:
  name: antigravity-dev
spec:
  client: antigravity
  selector:
    groups: [dev]
  settings:
    verbosity: low
    showTips: false
```

## Who gets a profile

A profile applies to a user when the user is in one of its `groups` or is one of its `principals`. If you set `attestation`, the request must also have that attestation (`user` or `attested`). A profile with no groups and no principals applies to no one.

## How profiles merge

The gateway merges all profiles that apply to the user and the requested client, in the order of their names. The merge works key by key:

- Each top-level key is one key.
- For `claude-code` profiles, each key inside `permissions` and inside `env` is one key. If profile `a` sets `env.FOO` and profile `b` sets `env.BAR`, the user gets both.
- For `antigravity` profiles, every top-level key is replaced as a whole.
- Other values, for example `hooks` in a `claude-code` profile, are replaced as a whole.

When two profiles set the same key, the profile with the later name wins. If a `claude-code` profile sets `permissions` or `env` to a value that is not an object, the gateway skips that profile and logs a warning.

## What happens on the client

The client changes only the keys that it wrote before, and it tracks each client in its own file (`owned-settings.json` for Claude Code and `owned-settings-antigravity.json` for Antigravity). If a user changed a key by hand, the client keeps the user's value and tells the session about it. If you remove a key from the profile, the client removes it from the file, but only if the file still holds the value that the client wrote. The [user guide](../user/README.md#settings-from-your-admin) tells users about these rules.

Do not put a hook in a `claude-code` profile unless you trust it on every computer. Claude Code runs hooks as commands on the user's computer, so a profile with hooks runs code on every client that gets it.
