<p align="center">
  <img src="docs/assets/logo.svg" width="96" height="96" alt="Codex2API">
</p>

<h1 align="center">Codex2API</h1>

<p align="center"><strong>Turn a pool of Codex accounts into a scheduled, observable OpenAI- and Anthropic-compatible API gateway</strong></p>

<p align="center">
  <a href="https://github.com/shiceai/codex2api/releases/latest"><img src="https://img.shields.io/github/v/release/shiceai/codex2api?style=flat-square" alt="Latest release"></a>
  <a href="https://github.com/shiceai/codex2api/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/shiceai/codex2api/ci.yml?branch=main&style=flat-square&label=CI" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/shiceai/codex2api?style=flat-square" alt="License"></a>
  <img src="https://img.shields.io/github/go-mod/go-version/shiceai/codex2api?style=flat-square&logo=go&logoColor=white" alt="Go version">
  <img src="https://img.shields.io/github/package-json/dependency-version/shiceai/codex2api/vue?filename=web%2Fpackage.json&style=flat-square&logo=vuedotjs&logoColor=white&label=Vue" alt="Vue version">
  <a href="https://github.com/shiceai/codex2api/pkgs/container/codex2api"><img src="https://img.shields.io/badge/Docker-ghcr.io-2496ED?style=flat-square&logo=docker&logoColor=white" alt="Docker image"></a>
  <img src="https://img.shields.io/badge/API-OpenAI%20%7C%20Anthropic-3941FF?style=flat-square" alt="API: OpenAI Responses, OpenAI Chat Completions, Anthropic Messages">
</p>

<p align="center"><a href="https://codex2api.pages.dev"><strong>Live demo</strong></a> (password <code>demo</code>, simulated data)</p>

<p align="center"><a href="README.md">简体中文</a> | English</p>

Manages multiple Codex accounts (the Codex allowance of ChatGPT accounts) with account selection, cooldown recovery, failover
and quota avoidance, and exposes the OpenAI Responses (also over WebSocket), Chat Completions, Anthropic Messages and image generation
(OpenAI Images) APIs so the Codex CLI, Claude Code, the OpenAI SDK and similar clients connect directly. Usage is priced at OpenAI's official rates, and it
ships with an admin console. It belongs to the same family as [AGY2API](https://github.com/shiceai/agy2api) and
[Kiro2API](https://github.com/shiceai/kiro2api), with the same admin console and deployment.

> **Risk notice**: this project reaches OpenAI's Codex APIs through ChatGPT accounts. This may violate OpenAI's terms of
> service, and accounts may be restricted or banned. For learning and technical research only; use at your own risk.

## Highlights

- **Requests that match the official Codex CLI**: the TLS handshake replays the raw ClientHello captured from the official CLI
  on Linux, Windows and macOS, with the same JA4 as the CLI, pinned by offline regression tests; request header names, case and
  order on HTTP/1.1, the WebSocket handshake, body compression and cookies follow the captures too, and connections are used the
  way the CLI uses them; the client version follows official releases, switching only after a scheduled offline capture confirms
  the new release sends requests of the same shape. Details and how to verify are in the
  [request shape](docs/api.md#请求形态) section (in Chinese)
- **The Codex CLI runs as is**: WebSocket on both the client and the upstream side, sending only the new part of the
  conversation; prewarming, the model catalog, the image tool and subagents all work, and subagents stay on their main
  conversation's account
- **A pool that acts on why a request failed**: same-account backoff when the upstream is overloaded, cooldowns until recovery
  for rate limits and exhausted quota, a forced token refresh before an account is treated as invalid, and policy refusals and
  context overflows returned to the client without switching accounts; a conversation stays on its account, and accounts close
  to a quota limit step aside
- **Three APIs plus images**: OpenAI Responses, Chat Completions, Anthropic Messages and OpenAI Images share one pool
- **Every call is visible**: per-stage timings, the upstream connection (new or reused, full conversation or only the new part),
  cost at official prices and the failure reason; alerts when an account has a problem or runs low on quota, and one-click
  upgrades from the admin console

## Features

### APIs

- **OpenAI Responses**: `/v1/responses` (streaming and non-streaming), also over WebSocket (the Codex CLI's
  `supports_websockets`) with prewarming and incremental continuation; the Codex CLI can read the gateway's model catalog
  (`model_catalog_url`) and runs each model with the upstream's own capabilities; OpenAI video understanding works too (the
  `video_read` tool, with the caller reading the video and returning frames and audio)
- **Chat Completions and Anthropic Messages**: converted to Responses for the upstream, with tool use, images, files, thinking and
  structured output; Anthropic effort and thinking budgets map to the upstream's reasoning levels, thinking blocks round-trip with
  their signatures, and `count_tokens` is available; in multi-turn conversations the gateway restores the previous turns' reasoning
- **Image generation**: `/v1/images/generations` and `/v1/images/edits` (JSON or multipart form), sent only to paid accounts
  that can generate images, with the official image models in the model list; the Codex CLI's image tool works through the
  gateway, and its images stay on the conversation's account

### Accounts and scheduling

- **Accounts**: add an account by signing in with ChatGPT in the admin console (and re-authorize later), or paste `auth.json`,
  tokens or account files exported from other gateways to import in bulk, binding the proxies named in those files; tokens are
  renewed a day before they expire
- **Client profiles and session identifiers**: the profile is the official CLI on Linux, Windows or macOS (which sets the TLS
  handshake and `User-Agent`), with a default that can be overridden per account; session identifiers are replaced with
  per-account values, so accounts in the pool are not linked through a shared session
- **Scheduling**: round robin, smart scoring or reset-first selection, automatic failover, and same-account retries when the
  upstream is overloaded or unreachable; accounts close to the limit of a quota window (5-hour, weekly) are avoided, and each window can have
  a usage cap; a conversation stays on the same account (recognizes session headers and `prompt_cache_key`, otherwise the opening
  of the conversation; Codex subagents follow their main conversation); a per-account concurrency limit (a default for each plan);
  reasoning items the upstream cannot recognize are cleaned out of the history, so conversations moved from another provider do
  not keep failing
- **Quota and subscriptions**: shows each account's quota windows and reset times, updated from the quota sent with each
  response; opens windows after a reset or on a schedule so the allowance starts counting earlier; shows the subscription expiry
  and reminds you before it lapses; shows each account's usage limit reset credits, which you can redeem from the quota dialog or
  have used automatically when the long-period quota runs out or a credit is about to expire; an account whose plan quota is used
  up rests until the reset, unless you turn on credit continuation for it to keep going on its purchased credits; estimates how
  many tokens, and how much cost, an account can handle per week and per month from its quota usage and the gateway's own usage
- **Lower risk**: optional warm-up for new accounts (gradual ramp-up) and ban protection (pauses the whole pool for a while after
  an account is suspended); a fixed egress proxy per account (http, https, socks5), with egress and latency-to-upstream tests,
  automatic retests of an unreachable proxy until it recovers, and per-proxy upload and download traffic (with a monthly reset day, or reset by hand);
  the time zone reported by Codex clients is rewritten to the account's egress (detected for each proxy, or set by hand);
  optionally, the workspace Git info reported by Codex clients (repository paths, remotes, commits) is stripped
- **Degradation check**: send the same test question to accounts from the Accounts page (the common candy puzzle is built in,
  and you can add your own); accounts that keep answering wrong or reason far less than usual are flagged as possibly degraded,
  and each account keeps its recent answers
- **API keys**: expiry, token cap, concurrency and requests per minute, allowed models, allowed account groups

### Usage and operations

- **Overview**: today's requests, tokens and cost with day-over-day change; today's availability, average time to first token
  and average output speed (also per 15 minutes, per account and per model); hourly request, token and latency trends, pool
  status, and usage by account and by model (excluding checks started from the Accounts page)
- **Usage and cost**: requests, tokens and cost for a time range (today, yesterday, the last few days) and filters; per-call
  details: cost estimated at OpenAI's official prices (service tier, long context, cache reads and writes, web search), optional
  downstream billing, per-stage timings and the upstream connection; failed requests show whether the error came from the upstream
  or the gateway, with a request summary and the raw upstream error; image requests record parameters such as size, quality
  and count
- **Alerts**: suspended accounts, invalid credentials, no available account, requests switched to another model, quota running
  low, subscriptions about to expire, reset credits used automatically, pool pauses, failed proxy tests, low disk space and
  more, sent to a generic webhook, DingTalk, Feishu, WeCom or Telegram
- **Operations**: a health check that lists what needs attention, background task results, process and host metrics, disk and
  database usage
- **Admin console**: works on desktop and mobile, light and dark themes; brute-force protection for the admin password, IP allow list
- **Online upgrades**: upgrade to a new release from the admin console in one click; a recreated Docker container keeps the new
  version

## Architecture

```mermaid
flowchart LR
    codex["Codex CLI and other<br/>Responses clients"] -->|Responses · WebSocket| auth
    openai["OpenAI SDK and others"] -->|Chat Completions| auth
    claude["Claude Code and other<br/>Anthropic clients"] -->|Anthropic Messages| auth
    subgraph gw["Codex2API"]
        auth["API key auth and limits"] --> pool["Scheduling<br/>cooldown · failover · quota avoidance"]
        pool -.-> usage["Usage and cost"]
        admin["Admin console"] -.->|accounts · keys · proxies| pool
    end
    pool -->|fixed egress proxy per account| upstream["Codex<br/>(ChatGPT backend)"]
```

## Quick start

One-line install (Linux, as a systemd service with a generated admin password; run it again to upgrade). The program, its
configuration and data all go into a new `codex2api` directory under the current one; `--dir` puts it elsewhere:

```bash
curl -fsSL https://github.com/shiceai/codex2api/releases/latest/download/install.sh | sudo bash
```

With Docker (the image supports linux/amd64 and linux/arm64), also in a `codex2api` directory under the current one:

```bash
curl -fsSL https://github.com/shiceai/codex2api/releases/latest/download/install.sh | bash -s -- --docker
```

The script downloads and verifies the SHA256; `--help` lists all options (version, listen address, uninstall and more).

Open `http://127.0.0.1:8251`, sign in with the admin password, add accounts on the Accounts page (sign in or paste
credentials), create an API key on the Keys page, and call the API (the Connect page in the admin console shows ready-to-copy
configuration with your address filled in):

```bash
curl http://127.0.0.1:8251/v1/responses \
  -H "Authorization: Bearer codex-xxxxx" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-5.6-luna","input":"Hello"}'
```

Model names come from the accounts' model catalogs (account details on the Accounts page, `/v1/models`). Before going public,
read the [deployment guide](docs/deploy.md) (in Chinese): HTTPS reverse proxy (WebSocket upgrades must be forwarded), restricting
admin access, backups and upgrades, uninstalling, and manual deployment. API details and usage accounting are in the
[API reference](docs/api.md) (in Chinese).

## Using with Codex

Put the key created in the admin console in the `CODEX2API_KEY` environment variable, then add a provider to
`~/.codex/config.toml`:

```toml
model = "gpt-5.6-luna"
model_provider = "codex2api"

[model_providers.codex2api]
name = "Codex2API"
base_url = "http://127.0.0.1:8251/v1"
env_key = "CODEX2API_KEY"
wire_api = "responses"
supports_websockets = true
model_catalog_url = "http://127.0.0.1:8251/v1/models"

[model_providers.codex2api.capabilities]
remote_compaction = "v2"

[model_providers.codex2api.http_headers]
X-OpenAI-Actor-Authorization = "proxy-managed"
```

- With `supports_websockets = true` the CLI connects over WebSocket, reusing the connection within a session and sending only
  the new part of the conversation; without it every request is a separate POST. Behind a reverse proxy, forward WebSocket
  upgrades; see the [deployment guide](docs/deploy.md#反向代理).
- `model_catalog_url` makes the CLI use the gateway's model catalog (capabilities and reasoning levels match the upstream);
  without it the CLI uses its built-in metadata.
- `remote_compaction = "v2"` lets the upstream compact long sessions, as it does when the CLI talks to OpenAI directly (the
  context is kept in encrypted form); without it the CLI replaces the history with a local text summary and loses more detail.
- Reasoning effort follows `model_reasoning_effort`, falling back to the nearest level a model supports; requests in a
  session stay on the same account.
- The header under `http_headers` turns on the CLI's image generation tool (without it the CLI offers no image generation);
  images go to the paid accounts in the pool and use their quota.

## Using with Claude Code

Claude Code sends `claude-*` model names by default. First add a rule under Settings → Models → Model aliases in the admin
console that maps them to a model in the pool (such as `claude-* => gpt-5.6-luna`), then start it with a new API key:

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:8251
export ANTHROPIC_AUTH_TOKEN=codex-xxxxx
claude
```

- Put the key in `ANTHROPIC_AUTH_TOKEN`: with `ANTHROPIC_API_KEY`, a Claude Code that has never signed in reports Not logged in.
- Instead of an alias, you can set a pool model name directly with `ANTHROPIC_MODEL` and related variables.
- Effort and thinking budgets map to the upstream's reasoning levels, falling back to the nearest level a model supports;
  WebSearch becomes the upstream's web search, and other server tools the upstream does not have are removed.

## Using the OpenAI SDK

Set the base URL to the gateway address plus `/v1` and the API key to the key created in the admin console:

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8251/v1", api_key="codex-xxxxx")
resp = client.responses.create(model="gpt-5.6-luna", input="Hello")
print(resp.output_text)
```

- Chat Completions (`client.chat.completions.create`) works too: set reasoning with `reasoning_effort` (a level the model does not
  support falls back to the nearest one), and the reasoning summary is in `reasoning_content`; see the [API reference](docs/api.md#openai-chat-completions) for the conversion rules.
- Responses is stateless only: send the full conversation every turn (`store: false`); over a WebSocket connection,
  `previous_response_id` can continue the previous response on that connection.
- The upstream does not accept parameters such as `max_output_tokens` and `temperature`, so they have no effect; requests with the
  same `prompt_cache_key` stay on the same account.

## Upgrading

- **Online upgrade**: when a new release is out, the version number in the admin console sidebar turns green with an up arrow;
  open it to read the changes and upgrade in one click. The service verifies the release, backs up the database and restarts in
  place, with a few seconds of downtime. The new program is kept in the data directory, so it survives a recreated Docker
  container or a systemd restart; if the new version fails to start it falls back automatically, and you can also roll back by
  hand. `CODEX2API_UPDATE=off` turns it off.
- **Manual upgrade**: run the install script above again (add `--docker` for Docker); with your own compose file, run
  `docker compose pull && docker compose up -d`.

See the [deployment guide](docs/deploy.md#在线升级) for details.

## Configuration

Common environment variables, set in `.env`; the full list is in the [deployment guide](docs/deploy.md#环境变量).

| Variable | Description | Default |
| --- | --- | --- |
| `CODEX2API_ADMIN_PASSWORD` | Admin password, required | — |
| `CODEX2API_ADDR` | Listen addresses, comma-separated (such as localhost plus a WireGuard address) | `:8251` |
| `CODEX2API_DATA_DIR` | Data directory (database and encryption key) | `./data` |
| `CODEX2API_ADMIN_ALLOW` | Only these IPs may reach the admin console (IPs or CIDRs, comma-separated) | Unrestricted |
| `CODEX2API_TRUSTED_PROXIES` | Trusted reverse proxies; client IPs are taken only from them | Loopback and private addresses |
| `CODEX2API_LOG_LEVEL` | Log level: `debug`, `info`, `warn`, `error` | `info` |
| `CODEX2API_UPDATE` | Online upgrades: checks for new versions daily and when the admin console opens; `off` disables it | On |

## Building from source

```bash
cd web && pnpm install && pnpm build && cd ..
CGO_ENABLED=0 go build -o bin/codex2api .
```

Or use `./scripts/build.sh`, which builds the frontend too, injects the version, and cross-compiles (such as
`./scripts/build.sh linux/amd64`).

## Development

```bash
# Built-in mock upstream, no real accounts needed; skips admin authentication
CODEX2API_EMBED_MOCK=true CODEX2API_ALLOW_NO_ADMIN_AUTH=true CODEX2API_DATA_DIR=./data_dev go run .

cd web && pnpm dev       # frontend hot reload; /api and /v1 go to :8251
bash scripts/check.sh    # pre-commit checks
```

Development conventions are in [AGENTS.md](AGENTS.md).

## License

[MIT](LICENSE)
