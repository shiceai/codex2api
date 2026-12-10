<h1 align="center">Codex2API</h1>

<p align="center"><strong>Turn a pool of Codex accounts into a scheduled, observable OpenAI- and Anthropic-compatible API gateway</strong></p>

<p align="center"><a href="README.md">简体中文</a> | English</p>

> **Work in progress, not ready for use.** The code starts from its sibling [Kiro2API](https://github.com/shiceai/kiro2api).
> The upstream is now Codex, and the OpenAI Responses, Chat Completions and Anthropic Messages inbound APIs are in
> place; the documents under `docs/` are not fully updated yet.

Goal: manage multiple Codex accounts (signed in with ChatGPT), handling account selection, cooldown recovery, failover
and quota avoidance, and expose the OpenAI Responses (also over WebSocket), Chat Completions and Anthropic Messages
APIs (Codex, Claude Code, the OpenAI SDK and similar clients connect directly), with a built-in admin console. Part of
the same series as [AGY2API](https://github.com/shiceai/agy2api) and Kiro2API, with the same admin console and deployment.

> **Risk notice**: this project reaches OpenAI's Codex API through ChatGPT accounts. This kind of use may violate
> OpenAI's terms of service, and accounts may be restricted or banned. For learning and technical research only; use at
> your own risk.

## Development

```bash
# Full check (gofmt, go vet, staticcheck, go test, frontend type check)
bash scripts/check.sh

# Build (frontend + backend, outputs bin/codex2api)
bash scripts/build.sh
```

Listens on `127.0.0.1:8251` by default; environment variables use the `CODEX2API_` prefix.

## License

[MIT](LICENSE)
