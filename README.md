<h1 align="center">Codex2API</h1>

<p align="center"><strong>把 Codex 账号池变成可调度、可观测的 OpenAI、Anthropic 兼容 API 网关</strong></p>

<p align="center">简体中文 | <a href="README_EN.md">English</a></p>

> **开发中，还不能正式使用。** 代码从同系列的 [Kiro2API](https://github.com/shiceai/kiro2api) 起步，上游已换成 Codex，
> OpenAI Responses、Chat Completions 和 Anthropic Messages 入站已接上；`docs/` 里的说明还没改完。

目标：管理多个 Codex 账号（ChatGPT 账号登录），负责选号、冷却恢复、失败换号和额度避让，对外提供 OpenAI Responses
（也能用 WebSocket 连）、Chat Completions 和 Anthropic Messages 接口（Codex、Claude Code、OpenAI SDK 等客户端可直接
接入），自带管理端。
和 [AGY2API](https://github.com/shiceai/agy2api)、Kiro2API 同系列，管理端和部署方式一致。

> **风险提示**：本项目经 ChatGPT 账号访问 OpenAI 的 Codex 接口，这种用法可能违反 OpenAI 的服务条款，
> 账号可能被限制或封禁。仅供学习和技术研究，风险自负。

## 开发

```bash
# 完整检查（gofmt、go vet、staticcheck、go test、前端类型检查）
bash scripts/check.sh

# 构建（前端 + 后端，输出 bin/codex2api）
bash scripts/build.sh
```

默认监听 `127.0.0.1:8251`，环境变量前缀 `CODEX2API_`。

## 许可证

[MIT](LICENSE)
