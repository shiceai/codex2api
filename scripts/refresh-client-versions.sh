#!/usr/bin/env bash
# 核对官方 Codex CLI 的新版本：npm 上的正式版比核对表（internal/codex/client-versions.json）里的都新时，下载它的
# Linux x64 版，在断网的容器里用假凭据离线实抓请求形态（scripts/clientcheck/capture.sh），和基准
# （internal/codex/client-shape.json）一致才把版本记进核对表。形态不同时打印差异、以失败退出，核对表不动：改代码和
# 基准后发版。
#
#   bash scripts/refresh-client-versions.sh                 查、实抓，一致就记进核对表（本地用）
#   bash scripts/refresh-client-versions.sh capture         只查和实抓，不改核对表（流水线的实抓任务）
#   bash scripts/refresh-client-versions.sh record <版本>   不运行 CLI：到 npm 核对版本后按基准记进核对表（流水线的提交任务）
#
# CLIENTCHECK_FORCE=true 时 npm 上的最新版已在核对表里也重抓一遍（检查实抓本身，记表时不变）。
#
# 流水线（.github/workflows/client-versions.yml）把实抓和提交分在两个任务里，运行 CLI 的任务只有读权限；在流水线里
# 实抓通过的版本写进 $GITHUB_OUTPUT（version），形态不同时差异写进 $GITHUB_STEP_SUMMARY。
# 在仓库根目录运行，要有 go、npm（含 node）、docker；Windows 上用 Git Bash 也能跑。
set -euo pipefail

TABLE=internal/codex/client-versions.json
BASELINE=internal/codex/client-shape.json
# IMAGE 是跑 CLI 的容器镜像。官方 Linux 版是静态链接的，镜像只要有 sh 和 coreutils；基准是在这个镜像里抓的。
IMAGE=buildpack-deps:bookworm-curl

die() {
	echo "$*" >&2
	exit 1
}

# release_doc <版本或 latest>：npm 上的版本文档，只取校验要用的字段（见 clientcheck pending）。
release_doc() {
	npm view "@openai/codex@$1" --json name version optionalDependencies
}

# hostpath <目录>：给 docker -v 用的宿主机绝对路径（Git Bash 下转成 Windows 路径）。
hostpath() {
	if command -v cygpath >/dev/null; then
		cygpath -w "$1"
	else
		(cd "$1" && pwd)
	fi
}

# capture：有新版本时实抓并比对。一致时 VERIFIED 是这个版本，没有新版本时为空，形态不同时以失败退出。
VERIFIED=
capture() {
	local version work cli
	local pending=(go run ./scripts/clientcheck pending -table "$TABLE")
	if [ "${CLIENTCHECK_FORCE:-}" = true ]; then
		pending+=(-force)
	fi
	version=$(release_doc latest | "${pending[@]}")
	if [ -z "$version" ]; then
		echo "没有要核对的新版本"
		return 0
	fi
	echo "== 核对 $version"
	work=$(mktemp -d)
	mkdir -p "$work/bin" "$work/pkg" "$work/cap"
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$work/bin/clientcheck" ./scripts/clientcheck
	cp scripts/clientcheck/capture.sh "$work/bin/capture.sh"
	(cd "$work/pkg" && npm pack --silent "@openai/codex@$version-linux-x64" >/dev/null)
	tar -xzf "$work"/pkg/*.tgz -C "$work/pkg" --wildcards '*/bin/codex'
	cli=$(find "$work/pkg" -type f -path '*/bin/codex')
	[ -n "$cli" ] && [ "$(printf '%s\n' "$cli" | wc -l)" -eq 1 ] || die "包里找不到唯一的 bin/codex"
	mv "$cli" "$work/bin/codex"
	rm -rf "$work/pkg"
	chmod +x "$work/bin/clientcheck" "$work/bin/codex"

	# CLI 在断网的容器里跑：程序目录只读，只有实抓目录可写，去掉所有特权。
	docker pull -q "$IMAGE" >/dev/null
	if ! MSYS_NO_PATHCONV=1 docker run --rm --network none --platform linux/amd64 --cap-drop ALL \
		--security-opt no-new-privileges --user "$(id -u):$(id -g)" \
		-v "$(hostpath "$work/bin"):/cc:ro" -v "$(hostpath "$work/cap"):/cap" \
		"$IMAGE" sh /cc/capture.sh /cc/clientcheck /cc/codex "$version" /cap; then
		for f in "$work"/cap/*.log; do
			[ -f "$f" ] && { echo "== $(basename "$f")"; tail -n 20 "$f"; }
		done
		die "实抓 $version 没有完成，记录在 $work/cap"
	fi

	if ! diff -u --label "基准" --label "$version" "$BASELINE" "$work/cap/shape.json" >"$work/shape.diff"; then
		cat "$work/shape.diff"
		if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
			{
				echo "## $version 的请求形态和基准不同"
				echo
				echo "核对表没动，声明的版本停在核对过的最后一个。改代码和基准（$BASELINE）后发版。"
				echo
				echo '```diff'
				cat "$work/shape.diff"
				echo '```'
			} >>"$GITHUB_STEP_SUMMARY"
		fi
		die "$version 的请求形态和基准不同，实抓结果在 $work/cap"
	fi
	rm -rf "$work"
	echo "$version 的请求形态和基准一致"
	VERIFIED=$version
	if [ -n "${GITHUB_OUTPUT:-}" ]; then
		echo "version=$version" >>"$GITHUB_OUTPUT"
	fi
}

# record <版本>：再到 npm 核对一遍（完整的正式发布、比表里的都新），按基准记进核对表。
record() {
	local version=$1 v
	[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "版本号 $version 不是正式版"
	v=$(release_doc "$version" | go run ./scripts/clientcheck pending -table "$TABLE" -version "$version")
	if [ -z "$v" ]; then
		echo "$version 已不是新版本，核对表不变"
		return 0
	fi
	go run ./scripts/clientcheck record -table "$TABLE" -baseline "$BASELINE" -version "$version"
}

case "${1:-}" in
"")
	capture
	if [ -n "$VERIFIED" ]; then
		record "$VERIFIED"
	fi
	;;
capture) capture ;;
record)
	[ $# -eq 2 ] || die "用法：$0 record <版本>"
	record "$2"
	;;
*) die "用法：$0 [capture | record <版本>]" ;;
esac
