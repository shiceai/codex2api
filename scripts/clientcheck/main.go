// clientcheck 离线核对官方 Codex CLI 新版本的请求形态，供 .github/workflows/client-versions.yml 定时运行（见
// scripts/refresh-client-versions.sh）。官方 CLI 在断网的容器里用假凭据跑，经这里的本地代理出网：代理记下每条连接的
// ClientHello 和请求（请求头按原始顺序和写法），不转发到上游，只回固定的应答，不碰真实账号。
//
//	clientcheck proxy   本地代理：-passthrough 只记握手就断开（CLI 走默认的 TLS），否则用自签 CA 解密（CLI 设
//	                    CODEX_CA_CERTIFICATE 信任它），记请求、回假应答（账号检查）或 403
//	clientcheck auth    写一份假的 auth.json（-expired 时令牌已过期，CLI 会先刷新）
//	clientcheck shape   把几轮的记录归纳成请求形态（见 internal/codex/clientshape）
//	clientcheck pending 校验 npm 上的版本文档，比核对表里的都新时打印版本号
//	clientcheck record  形态和基准一致时把版本记进核对表
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmds := map[string]func([]string) error{"proxy": runProxy, "auth": runAuth, "shape": runShape, "pending": runPending, "record": runRecord}
	run := cmds[os.Args[1]]
	if run == nil {
		usage()
	}
	if err := run(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "clientcheck:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: clientcheck proxy|auth|shape|pending|record [flags]")
	os.Exit(2)
}
