#!/bin/sh
# 在断网的容器里（docker run --network none）离线实抓官方 Codex CLI 的请求形态，由 scripts/refresh-client-versions.sh
# 调用。CLI 用假凭据，经 clientcheck 的本地代理出网：代理只记握手和请求、回固定应答，不转发到上游。跑四轮：
#   hello   只记握手（CLI 走默认的 TLS，Linux 上 HTTP 是 OpenSSL）
#   ws      解密，开着 WebSocket（连不上后改走 HTTP）
#   http    解密，关了 WebSocket
#   refresh 解密，令牌已过期（先刷新）
# 最后归纳成 shape.json（见 clientcheck shape）。
#
# 用法：capture.sh <clientcheck> <codex> <版本> <输出目录>
set -eu

CC=$1
CLI=$2
VERSION=$3
OUT=$4
ADDR=127.0.0.1:18260
# CLI 的数据目录不放系统临时目录（放那里 CLI 会告警、不建辅助程序），放输出目录下。
WORK="$OUT/work"
rm -rf "$WORK"
export HOME="$WORK/home"
mkdir -p "$HOME"
unset TERM

"$CLI" --version

# run <轮次> <proxy 参数> <auth 参数> [config.toml 内容]
run() {
	label=$1
	proxy_flags=$2
	auth_flags=$3
	config=${4:-}
	home="$WORK/$label"
	mkdir -p "$home"
	# shellcheck disable=SC2086
	"$CC" auth $auth_flags >"$home/auth.json"
	if [ -n "$config" ]; then
		printf '%s\n' "$config" >"$home/config.toml"
	fi
	rm -f "$OUT/$label.jsonl"
	# shellcheck disable=SC2086
	"$CC" proxy -listen "$ADDR" -out "$OUT/$label.jsonl" -ca "$WORK/ca" $proxy_flags 2>>"$OUT/proxy.log" &
	pid=$!
	i=0
	while [ ! -f "$OUT/$label.jsonl" ]; do
		i=$((i + 1))
		if [ $i -gt 100 ]; then
			echo "代理没起来" >&2
			exit 1
		fi
		sleep 0.1
	done
	echo "== $label"
	(
		export CODEX_HOME="$home" HTTPS_PROXY="http://$ADDR" HTTP_PROXY="http://$ADDR"
		# 只记握手那轮不设 CA：设了 CODEX_CA_CERTIFICATE（哪怕是空的）CLI 的 HTTP 会改用 rustls。
		if [ -z "$proxy_flags" ]; then
			export CODEX_CA_CERTIFICATE="$WORK/ca/ca.pem"
		fi
		timeout 150 "$CLI" exec --skip-git-repo-check "hi" </dev/null >"$OUT/$label.log" 2>&1 || true
	)
	kill "$pid" 2>/dev/null || true
	wait "$pid" 2>/dev/null || true
}

run hello -passthrough ""
run ws "" ""
run http "" "" 'model_provider = "clientcheck"

[model_providers.clientcheck]
name = "OpenAI"
base_url = "https://chatgpt.com/backend-api/codex"
wire_api = "responses"
requires_openai_auth = true
supports_websockets = false'
run refresh "" -expired

"$CC" shape -version "$VERSION" -hello "$OUT/hello.jsonl" -ws "$OUT/ws.jsonl" -http "$OUT/http.jsonl" \
	-refresh "$OUT/refresh.jsonl" >"$OUT/shape.json"
echo "== shape $OUT/shape.json"
