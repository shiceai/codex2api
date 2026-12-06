<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg">
    <img src="docs/assets/logo.svg" width="96" height="96" alt="Codex2API">
  </picture>
</p>

<h1 align="center">Codex2API</h1>

<p align="center"><strong>Turn a pool of Kiro accounts into a schedulable, observable Anthropic-, OpenAI- and Gemini-compatible API gateway</strong></p>

<p align="center">
  <a href="https://github.com/shiceai/codex2api/releases/latest"><img src="https://img.shields.io/github/v/release/shiceai/codex2api?style=flat-square" alt="Latest release"></a>
  <a href="https://github.com/shiceai/codex2api/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/shiceai/codex2api/ci.yml?branch=main&style=flat-square&label=CI" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/shiceai/codex2api?style=flat-square" alt="License"></a>
  <img src="https://img.shields.io/github/go-mod/go-version/shiceai/codex2api?style=flat-square&logo=go&logoColor=white" alt="Go version">
  <img src="https://img.shields.io/github/package-json/dependency-version/shiceai/codex2api/vue?filename=web%2Fpackage.json&style=flat-square&logo=vuedotjs&logoColor=white&label=Vue" alt="Vue version">
  <a href="https://github.com/shiceai/codex2api/pkgs/container/codex2api"><img src="https://img.shields.io/badge/Docker-ghcr.io-2496ED?style=flat-square&logo=docker&logoColor=white" alt="Docker image"></a>
  <img src="https://img.shields.io/badge/API-Anthropic%20%7C%20OpenAI%20%7C%20Gemini-D97757?style=flat-square" alt="API: Anthropic Messages, OpenAI Chat Completions, OpenAI Responses, Gemini">
</p>

<p align="center"><a href="https://codex2api.pages.dev"><strong>Live demo</strong></a> (password <code>demo</code>, simulated data)</p>

<p align="center"><a href="README.md">简体中文</a> | English</p>

Manages multiple Kiro accounts (Kiro API keys) with account selection, cooldown recovery, failover and quota avoidance,
and exposes the Anthropic Messages, OpenAI Chat Completions, Responses and Gemini APIs so Claude Code, Codex, the OpenAI SDK, the Gemini SDK and similar clients connect directly. Usage is recorded and reported
to downstream clients the way the official API would report it, and it ships with an admin console.

> **Risk notice**: this project reaches AWS's Kiro / Amazon Q APIs through Kiro accounts. This may violate Kiro's terms
> of service, and accounts may be restricted or banned. For learning and technical research only; use at your own risk.

## Features

- **Anthropic API**: `/v1/messages` (streaming and non-streaming), `count_tokens` and the model list, with tool use, images and
  thinking (signatures round-trip unchanged); official model names sent by Claude Code map to the pool's models automatically
- **OpenAI API**: `/v1/chat/completions` and `/v1/responses` (streaming and non-streaming) with tool use, images and thinking;
  the model list switches to the OpenAI format based on request headers. The Responses API works with Codex (stateless;
  namespaced tools, custom tools and thinking signatures round-trip)
- **Gemini API**: `generateContent`, `streamGenerateContent`, `countTokens` and the model list (under `/v1beta` or `/v1`) with
  function calling, images and thinking (signatures round-trip with the history); the Google Gen AI SDK connects directly
- **Remote images**: optionally, the gateway downloads image URLs in requests and hands the data to Kiro (Kiro only accepts
  image data); public addresses only, for every API
- **Usage the official way**: input tokens exclude Kiro's own system prompt (measured per model automatically); prompt caching is
  simulated by the official rules and reported as cache reads and writes, so long sessions are not overbilled downstream at official
  prices; optional alignment to credits makes input-heavy requests billed at a fixed downstream rate equal their credit cost
- **Scheduling**: round robin, smart scoring or reset-first selection, cooldown per account and model, automatic failover,
  avoiding accounts low on credits, keeping a conversation on the same account (recognizes Claude Code sessions, `X-Session-Id` and
  `prompt_cache_key`), and a per-account concurrency limit (defaults by plan tier)
- **Accounts**: paste or drop Kiro API keys to import in bulk, checking credits and the model catalog before adding; shows credit usage
  (plan, trial, bonus) and the reset time, disables accounts automatically when a key becomes invalid or the account is suspended,
  tests accounts individually, and checks suspended accounts in one click to re-enable those that were reinstated
- **Lower risk**: a fixed machine ID per key, and the declared client version follows Kiro's official releases automatically;
  optional warm-up for new accounts (gradual ramp-up) and request pacing; optional ban protection that pauses the whole pool for a
  while after an account is suspended
- **Egress proxies**: a fixed egress proxy per account (http, https, socks5), with egress and latency-to-Kiro tests
- **API keys**: expiry, token cap, allowed models, allowed account groups
- **Overview**: today's requests, tokens, official-price cost and credits with day-over-day change; hourly request, token and latency
  trends, pool status, and usage per account and per model
- **Usage and cost**: per-call details: estimated cost at official prices (including cache reads and writes), the credits the
  upstream actually charged with their dollar value, and optional downstream billing; failures say whether the error came from the
  upstream or the gateway, with a request summary and the raw upstream error, and request bodies can optionally be saved;
  truncated or refused replies show their stop reason
- **Alerts**: suspended accounts, invalid keys, no available account, credits running low, pool pause, failed proxy checks, low disk space
  and more, sent to a generic webhook, DingTalk, Feishu, WeCom or Telegram
- **Operations**: a health check listing what needs attention, background task results, process and host metrics, disk and database usage
- **Admin console**: works on desktop and mobile, light and dark themes; brute-force protection for the admin password and an IP allowlist
- **Online upgrade**: one click in the admin console to the latest release, kept after Docker containers are recreated

## Architecture

```mermaid
flowchart LR
    claude["Claude Code and other<br/>Anthropic clients"] -->|Anthropic Messages| auth
    openai["Codex, OpenAI SDK and other<br/>OpenAI clients"] -->|Chat Completions · Responses| auth
    gemini["Gemini SDK and other<br/>Gemini clients"] -->|generateContent| auth
    subgraph gw["Codex2API"]
        auth["API key auth and limits"] --> pool["Scheduling<br/>cooldown · failover · quota avoidance"]
        pool -.-> usage["Usage and cost<br/>system prompt deduction · cache simulation"]
        admin["Admin console"] -.->|accounts · keys · proxies| pool
    end
    pool -->|fixed egress proxy per account| kiro["Kiro<br/>(AWS)"]
```

## Quick start

One-line install (Linux, installed as a systemd service with a generated admin password; run it again to upgrade). The program,
configuration and data go into a new `codex2api` directory under the current directory; `--dir` picks another location:

```bash
curl -fsSL https://github.com/shiceai/codex2api/releases/latest/download/install.sh | sudo bash
```

With Docker (images for linux/amd64 and linux/arm64), also in a `codex2api` directory under the current directory:

```bash
curl -fsSL https://github.com/shiceai/codex2api/releases/latest/download/install.sh | bash -s -- --docker
```

The script downloads and verifies SHA256 checksums; `--help` lists all options (version, listen address, uninstall and more).

Open `http://127.0.0.1:8251`, sign in with the admin password, add Kiro API keys on the Accounts page, create an API key on the
Keys page, and call the gateway (the admin console's Connect page gives ready-to-copy configurations):

```bash
curl http://127.0.0.1:8251/v1/messages \
  -H "x-api-key: codex-xxxxx" \
  -H "Content-Type: application/json" \
  -d '{"model":"claude-sonnet-5-5","max_tokens":1024,"messages":[{"role":"user","content":"Hello"}]}'
```

Before going public, read the [deployment guide](docs/deploy.md) (Chinese): HTTPS reverse proxy, admin access restrictions,
backups and upgrades, uninstalling, and manual deployment. API details and usage accounting are in the [API notes](docs/api.md) (Chinese).

## Using with Claude Code

Create an API key on the Keys page, then:

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:8251
export ANTHROPIC_AUTH_TOKEN=codex-xxxxx
claude
```

- Put the key in `ANTHROPIC_AUTH_TOKEN`: with `ANTHROPIC_API_KEY`, a Claude Code that has never signed in reports Not logged in.
- Model names sent by Claude Code (such as `claude-sonnet-5-5`) map to the pool's models automatically, no aliases needed; to use
  another model: `claude --model claude-opus-5-5`.
- Thinking follows the official API: unless the client asks, Opus 4.7, Sonnet 5 and later return only the signature, not the
  thinking text (switch to always returning it under Settings → Request handling); signatures round-trip unchanged.
- WebSearch goes through Kiro's search endpoint and uses no credits; usage adds the official $0.01 per search. Other server
  tools (such as WebFetch) are not supported yet.
- Cache reads and writes in usage are simulated by the official rules (Kiro does not report them); turn this off under
  Settings → Prices → Usage metering.

## Using with Codex

Put a key created in the admin console in the `CODEX2API_KEY` environment variable, then add a provider to `~/.codex/config.toml`:

```toml
model = "claude-sonnet-5-5"
model_provider = "codex2api"

[model_providers.codex2api]
name = "Codex2API"
base_url = "http://127.0.0.1:8251/v1"
env_key = "CODEX2API_KEY"
wire_api = "responses"
```

- Codex does not know Claude model names and warns "Model metadata ... not found" at startup; it still works, but Codex then
  offers no `apply_patch` and edits files through shell commands. GPT models in the pool that Codex knows (such as
  `gpt-5.6-terra`) run with the official toolset.
- Thinking effort follows Codex's `model_reasoning_effort` (medium by default); thinking summaries show as usual and
  signatures round-trip between turns.
- Requests in the same session prefer the same account (keyed by Codex's session ID); Codex's built-in web search
  (`web_search`) has no upstream counterpart and is dropped.

## Using with the OpenAI SDK

Set the base URL to the gateway address plus `/v1` and the API key to a key created in the admin console:

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8251/v1", api_key="codex-xxxxx")
resp = client.chat.completions.create(
    model="claude-sonnet-5-5",
    messages=[{"role": "user", "content": "Hello"}],
)
print(resp.choices[0].message.content)
```

- For thinking pass `reasoning_effort` (such as `high`); the thinking text is in `reasoning_content`. Thinking in the history
  is not sent upstream.
- Parameters the upstream does not support, such as `temperature`, `stop` and structured output (`response_format`), are
  ignored; see the [API notes](docs/api.md#openai-chat-completions) (Chinese) for the conversion rules.
- Requests with the same `prompt_cache_key` prefer the same account; cache reads and writes are simulated the way OpenAI
  caches automatically.
- The Responses API (`client.responses.create`) also works, statelessly only: send the whole conversation every turn;
  `previous_response_id` is not supported. See the [API notes](docs/api.md#openai-responses).

## Using with the Gemini SDK

Set the base URL to the gateway address (no path) and the API key to a key created in the admin console:

```python
from google import genai

client = genai.Client(api_key="codex-xxxxx", http_options={"base_url": "http://127.0.0.1:8251"})
resp = client.models.generate_content(model="claude-sonnet-5-5", contents="Hello")
print(resp.text)
```

- For thinking set `thinking_config` in `config` (`thinking_level` or `thinking_budget`); with `include_thoughts=True` the thought
  summary is returned. In multi-turn conversations send the model's replies back unchanged (`client.chats` does this) and the
  thinking signatures round-trip with the history.
- Function calls carry an `id`; send it back with the result. Gemini's built-in tools (Google Search, code execution and so on)
  have no upstream counterpart and are dropped; parameters such as `temperature` and structured output (`response_schema`) are
  ignored. See the [API notes](docs/api.md#gemini).

## Upgrading

- **Online upgrade**: when a new release is out, the version number in the admin sidebar turns green with an up arrow; open it to read
  the release notes and upgrade in one click. The service verifies the release package, backs up the database and restarts in place
  within seconds. The new program lives in the data directory, so it survives Docker container recreation and systemd restarts; a new
  version that fails to start rolls back automatically, and you can also undo it manually. `CODEX2API_UPDATE=off` disables it.
- **Manual upgrade**: run the install script again (add `--docker` for Docker); with your own compose file, run
  `docker compose pull && docker compose up -d`.

See the [deployment guide](docs/deploy.md#在线升级) (Chinese).

## Configuration

Common environment variables, set in `.env`; the full list is in the [deployment guide](docs/deploy.md#环境变量) (Chinese).

| Variable | Description | Default |
| --- | --- | --- |
| `CODEX2API_ADMIN_PASSWORD` | Admin password, required | — |
| `CODEX2API_ADDR` | Listen addresses, comma-separated (such as localhost plus a WireGuard address) | `:8251` |
| `CODEX2API_DATA_DIR` | Data directory (database and encryption key) | `./data` |
| `CODEX2API_ADMIN_ALLOW` | Only these IPs may reach the admin console (IPs or CIDRs, comma-separated) | Unrestricted |
| `CODEX2API_TRUSTED_PROXIES` | Trusted reverse proxies; client IPs are taken only from what they forward | Loopback and private addresses |
| `CODEX2API_LOG_LEVEL` | Log level: `debug`, `info`, `warn`, `error` | `info` |
| `CODEX2API_UPDATE` | Online upgrade: check for new versions daily and when the admin console opens; `off` disables it (no GitHub access) | On |

## Building from source

```bash
cd web && pnpm install && pnpm build && cd ..
CGO_ENABLED=0 go build -o bin/codex2api .
```

Or use `./scripts/build.sh`, which also builds the frontend, injects the version and supports cross-compiling
(such as `./scripts/build.sh linux/amd64`).

## Development

```bash
# Use the built-in mock upstream, no real account needed; skip admin authentication
CODEX2API_EMBED_MOCK=true CODEX2API_ALLOW_NO_ADMIN_AUTH=true CODEX2API_DATA_DIR=./data_dev go run .

cd web && pnpm dev       # frontend hot reload, /api and /v1 proxied to :8251
bash scripts/check.sh    # pre-commit checks
```

Development conventions are in [AGENTS.md](AGENTS.md).

## License

[MIT](LICENSE)
