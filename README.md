# AHT

AHT (Agent Harness Tracker) gives you one local view of your sessions across
coding-agent harnesses such as Claude Code and Codex. See what agents are doing,
find their terminal panes, and search past conversations.

[![tests](https://img.shields.io/github/actions/workflow/status/zigai/aht/ci.yml?branch=master&label=tests&labelColor=30363d)](https://github.com/zigai/aht/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/zigai/aht?label=release&color=blue&logo=github&labelColor=30363d)](https://github.com/zigai/aht/releases/latest)
[![go](https://img.shields.io/github/go-mod/go-version/zigai/aht?label=&logo=go&logoColor=white&labelColor=30363d)](go.mod)
[![reference](https://img.shields.io/badge/reference-007d9c?logo=go&logoColor=white&labelColor=30363d)](https://pkg.go.dev/github.com/zigai/aht/v2/pkg/aht)
[![license](https://img.shields.io/github/license/zigai/aht?label=license&labelColor=30363d)](LICENSE)

- **Live tracking:** Follow session activity and locations across tmux, Zellij, herdr, and Tern.
- **Conversation search:** Find past conversations, including sessions created before AHT was installed.
- **Go API and JSON output:** Build tools that query session state and subscribe to changes.

Supported harnesses: [`claude`](https://code.claude.com/docs/en/overview),
[`codex`](https://github.com/openai/codex), [`pi`](https://github.com/earendil-works/pi),
[`opencode`](https://github.com/anomalyco/opencode), [`omp`](https://github.com/can1357/oh-my-pi),
[`hermes`](https://github.com/NousResearch/hermes-agent),
[`openclaw`](https://github.com/openclaw/openclaw), [`grok`](https://github.com/superagent-ai/grok-cli),
[`cursor`](https://cursor.com), [`copilot`](https://github.com/features/copilot),
[`cline`](https://github.com/cline/cline), [`kimi-code`](https://github.com/MoonshotAI/kimi-code),
[`goose`](https://github.com/block/goose),
[`agy`](https://github.com/google-antigravity/antigravity-cli),
[`kilo`](https://github.com/kilo-org/kilocode),
[`droid`](https://factory.ai),
[`amp`](https://ampcode.com),
[`crush`](https://github.com/charmbracelet/crush),
[`qwen`](https://github.com/QwenLM/qwen-code),
[`prime-agent`](https://github.com/PrimeIntellect-ai/prime-agent),
[`jcode`](https://github.com/1jehuang/jcode),
[`fx`](https://github.com/vercel-labs/fx).

## Installation

```sh
go install github.com/zigai/aht/v2@latest
```

Requires Linux, macOS, or Windows, and Go 1.27.5 or newer.

## Quick start

Install your chosen harnesses, then set up tracking:

```sh
aht manage setup claude codex
```

Start a harness session, then list sessions or follow changes:

```sh
aht list
aht watch
```

Search past conversations:

```sh
aht search "refresh token"
aht search retry backoff --same-message --sort relevance --no-refresh
aht search migration --any-of jsonb,is_json --file models.py --include-tool-calls
aht search --tool apply_patch --since 7d --no-subagents --count
```

Read one conversation from the results by its session ID or a unique prefix:

```sh
aht show 0f3c2a --tail 5
aht show 0f3c2a --around-line 120 --context 5 --highlight token
```

## Configuration

AHT works without configuration.

`aht manage config init` writes a commented `~/.config/aht/config.toml` with every setting and
its default. `aht manage config --help` lists commands to inspect and change them.

| Environment variable | Overrides                            | Default                                       |
| -------------------- | ------------------------------------ | --------------------------------------------- |
| `AHT_CONFIG`         | Configuration file (`--config` wins) | `~/.config/aht/config.toml`                   |
| `AHT_STATE_DIR`      | State directory                      | `$XDG_STATE_HOME/aht` or `~/.local/state/aht` |
| `AHT_STORE`          | Registry file (`--store` wins)       | `state.json` in the state directory           |
| `AHT_SOCKET`         | Tracker socket                       | Registry file path + `.sock`                  |

## Hook installation

Install hooks without starting the tracker, or print what an install would write:

```sh
aht manage integrations install all
aht manage integrations install codex --dry-run --show-content
```

Installing for Codex also marks the AHT hooks, and only those, as trusted. It
fails if the Codex CLI is missing.

## Go library

```sh
go get github.com/zigai/aht/v2
```

See the [package documentation](https://pkg.go.dev/github.com/zigai/aht/v2/pkg/aht) for the
API guide and examples.

## Fake model provider

`fakeprovider` serves a scripted Anthropic-, OpenAI-, and Gemini-compatible model API for tests.
On Linux and macOS it also starts an installed harness against that API in a separate home
directory. Release archives include it.

```sh
go install github.com/zigai/aht/v2/cmd/fakeprovider@latest
fakeprovider serve
fakeprovider start pi
```

Go tests can use [`pkg/fakeprovider`](https://pkg.go.dev/github.com/zigai/aht/v2/pkg/fakeprovider)
and [`pkg/fakeprovider/launch`](https://pkg.go.dev/github.com/zigai/aht/v2/pkg/fakeprovider/launch).

## License

[MIT](LICENSE)
