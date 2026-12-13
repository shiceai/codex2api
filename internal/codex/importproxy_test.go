package codex

import (
	"errors"
	"testing"

	"github.com/shiceai/codex2api/internal/upstream"
)

// 账号文件里指定的代理：outboundProxyUrl 直接给地址（空串是直连），proxy_key 引用条目里或文件里的 proxies。
func TestImportProxy(t *testing.T) {
	const socks = `{"proxy_key":"p1","protocol":"socks5","host":"10.0.0.1","port":1080,"username":"u","password":"p@ss","status":"active","expires_at":null}`
	cases := []struct {
		name, raw string
		want      string
		specified bool
		bad       bool
	}{
		{name: "没指定", raw: `{"refresh_token":"rt"}`},
		{name: "单个令牌", raw: "rt_abc"},
		{name: "outboundProxyUrl", raw: `{"refresh_token":"rt","outboundProxyUrl":" http://1.2.3.4:8080 "}`, want: "http://1.2.3.4:8080", specified: true},
		{name: "outboundProxyUrl 空串是直连", raw: `{"refresh_token":"rt","outboundProxyUrl":""}`, specified: true},
		{name: "outbound_proxy_url 为 null 看 proxy_key", raw: `{"outbound_proxy_url":null,"proxy_key":"p1","proxies":[` + socks + `]}`,
			want: "socks5h://u:p%40ss@10.0.0.1:1080", specified: true},
		{name: "outboundProxyUrl 不是字符串", raw: `{"outboundProxyUrl":1}`, bad: true},
		{name: "条目里的 proxies", raw: `{"proxy_key":"p1","proxies":[` + socks + `]}`, want: "socks5h://u:p%40ss@10.0.0.1:1080", specified: true},
		{name: "文件里的 proxies", raw: `{"proxies":[{"proxy_key":"p2","protocol":"http","host":"h.example","port":3128}],"accounts":[{"proxy_key":"p2"}]}`,
			want: "http://h.example:3128", specified: true},
		{name: "data 里的 proxies", raw: `{"data":{"proxies":[{"proxy_key":"p2","protocol":"https","host":"::1","port":443,"username":"u"}],"accounts":[{"proxy_key":"p2"}]}}`,
			want: "https://u@[::1]:443", specified: true},
		{name: "按平台分组的账号文件", raw: `{"version":1,"documents":[{"provider":"openai","accounts":[{"outboundProxyUrl":"socks5://5.6.7.8:1080","credentials":{"refreshToken":"rt"}}]}]}`,
			want: "socks5://5.6.7.8:1080", specified: true},
		{name: "proxy_key 为 null", raw: `{"proxy_key":null}`},
		{name: "proxy_key 为空", raw: `{"proxy_key":""}`, bad: true},
		{name: "找不到", raw: `{"proxy_key":"p9","proxies":[` + socks + `]}`, bad: true},
		{name: "重复", raw: `{"proxy_key":"p1","proxies":[` + socks + `,` + socks + `]}`, bad: true},
		{name: "停用的", raw: `{"proxy_key":"p1","proxies":[{"proxy_key":"p1","protocol":"http","host":"h","port":80,"status":"disabled"}]}`, bad: true},
		{name: "有到期时间", raw: `{"proxy_key":"p1","proxies":[{"proxy_key":"p1","protocol":"http","host":"h","port":80,"expires_at":"2027-01-01T00:00:00Z"}]}`, bad: true},
		{name: "配了回退", raw: `{"proxy_key":"p1","proxies":[{"proxy_key":"p1","protocol":"http","host":"h","port":80,"fallback_mode":"direct"}]}`, bad: true},
		{name: "回退为 none", raw: `{"proxy_key":"p1","proxies":[{"proxy_key":"p1","protocol":"http","host":"h","port":80,"fallback_mode":"none"}]}`,
			want: "http://h:80", specified: true},
		{name: "协议不支持", raw: `{"proxy_key":"p1","proxies":[{"proxy_key":"p1","protocol":"ftp","host":"h","port":21}]}`, bad: true},
		{name: "端口不对", raw: `{"proxy_key":"p1","proxies":[{"proxy_key":"p1","protocol":"http","host":"h","port":0}]}`, bad: true},
		{name: "没有主机", raw: `{"proxy_key":"p1","proxies":[{"proxy_key":"p1","protocol":"http","port":80}]}`, bad: true},
	}
	a := &Adapter{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, specified, err := a.ImportProxy(c.raw)
			if c.bad {
				if !errors.Is(err, upstream.ErrInvalidCredential) {
					t.Fatalf("应拒绝：%q %v %v", got, specified, err)
				}
				return
			}
			if err != nil || got != c.want || specified != c.specified {
				t.Fatalf("got %q %v %v", got, specified, err)
			}
		})
	}
}
