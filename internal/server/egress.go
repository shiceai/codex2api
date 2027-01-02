package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/shiceai/codex2api/internal/outbound"
	"github.com/shiceai/codex2api/internal/store"
)

// 代理测试：都从服务器发起。经代理取出口信息，再测两个延迟。两个第三方都只看到代理的出口 IP。
//   - 出口：ipinfo.io 给 IP、国家、地区、城市、运营商和时区；取不到时（如被限流）退回 Cloudflare 的 trace，只有 IP 和国家。
//     这是"这一刻经代理访问它们看到的出口"，按域名分流的代理访问上游时可能不同。
//   - 延迟：新建连接经代理请求两次上游适配给的探测地址（upstream.Pinger，上游的接入点，不带账号信息、不碰生成和
//     额度接口）。到代理是服务器和代理建立 TCP 连接的耗时；到上游是第二次请求在已建好的连接上的往返，不含建连和握手，
//     约等于连接复用时每个请求经代理多出的网络延迟。适配没给探测地址时只测出口。

// 取出口用的地址，测试时替换。
var (
	egressGeoURL   = "https://ipinfo.io/json"
	egressTraceURL = "https://www.cloudflare.com/cdn-cgi/trace"
)

const (
	egressTimeout = 15 * time.Second
	// egressRecheck 是自动重新测试的间隔：后台每 egressScan 扫一次，超过它没测试的启用代理重新测试；上次没通过的每次都测，
	// 直到恢复。
	egressRecheck    = 24 * time.Hour
	egressScan       = 5 * time.Minute
	egressStartDelay = 30 * time.Second
	// proxyRetestGap 是请求连不上代理时马上测试的最短间隔（同一个代理）：代理坏了时请求会接连撞上，测一次就够。
	proxyRetestGap = time.Minute
	// proxyRetestTimeout 是请求连不上代理时测试一次的上限。
	proxyRetestTimeout = 2 * time.Minute
)

// proxyClient 返回经代理出网的一次性客户端（自己的连接池，用完 CloseIdleConnections）。流量计到这个代理上（tr）。
func proxyClient(tr *outbound.Traffic, proxyURL string) (*http.Client, error) {
	u, err := outbound.ParseProxy(proxyURL)
	if err != nil {
		return nil, err
	}
	return &http.Client{Timeout: egressTimeout, Transport: &http.Transport{
		Proxy:                  http.ProxyURL(u),
		DialContext:            tr.DialContext(proxyURL, net.Dialer{Timeout: egressTimeout, KeepAlive: 30 * time.Second}),
		OnProxyConnectResponse: outbound.RejectProxyConnect,
		TLSHandshakeTimeout:    10 * time.Second,
	}}, nil
}

// testProxy 测试一个代理：先取出口，再经代理请求 pingURL 测延迟（为空时不测）。连不上代理时只有 Error。流量计到 tr 上。
func testProxy(ctx context.Context, tr *outbound.Traffic, proxyURL, pingURL string) store.ProxyCheck {
	client, err := proxyClient(tr, proxyURL)
	if err != nil {
		return store.ProxyCheck{Error: err.Error()}
	}
	defer client.CloseIdleConnections()
	c, err := egressGeo(ctx, client)
	if err != nil {
		if outbound.IsProxyError(err) {
			return store.ProxyCheck{Error: "连不上代理：" + proxyCause(err)}
		}
		var traceErr error
		if c, traceErr = egressTrace(ctx, client); traceErr != nil {
			if outbound.IsProxyError(traceErr) {
				return store.ProxyCheck{Error: "连不上代理：" + proxyCause(traceErr)}
			}
			return store.ProxyCheck{Error: "经代理取不到出口 IP：" + unwrapURLErr(traceErr)}
		}
	}
	if pingURL == "" {
		return c
	}
	connect, rtt, err := latency(ctx, tr, proxyURL, pingURL)
	c.ConnectMs = connect
	if err != nil {
		c.Error = "出口正常，但经代理连不上上游：" + err.Error()
		return c
	}
	c.LatencyMs = rtt
	return c
}

// egressGeo 经代理取 ipinfo.io 的出口信息。
func egressGeo(ctx context.Context, client *http.Client) (store.ProxyCheck, error) {
	body, err := proxyGet(ctx, client, egressGeoURL)
	if err != nil {
		return store.ProxyCheck{}, err
	}
	var v struct {
		IP, City, Region, Country, Org, Timezone string
	}
	if err := json.Unmarshal(body, &v); err != nil || v.IP == "" {
		return store.ProxyCheck{}, errors.New("出口信息格式不对")
	}
	if zoneName(v.Timezone) != nil {
		v.Timezone = "" // 认不出的不记，免得发给上游
	}
	return store.ProxyCheck{IP: v.IP, Country: v.Country, Region: v.Region, City: v.City, Org: v.Org, Timezone: v.Timezone}, nil
}

// egressTrace 经代理取 Cloudflare trace 里的出口 IP 和国家（ipinfo 取不到时用）。
func egressTrace(ctx context.Context, client *http.Client) (store.ProxyCheck, error) {
	body, err := proxyGet(ctx, client, egressTraceURL)
	if err != nil {
		return store.ProxyCheck{}, err
	}
	var c store.ProxyCheck
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), "=")
		switch k {
		case "ip":
			c.IP = v
		case "loc":
			c.Country = v
		}
	}
	if c.IP == "" {
		return c, errors.New("没有返回出口 IP")
	}
	return c, nil
}

func proxyGet(ctx context.Context, client *http.Client, target string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("返回 HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<16))
}

// latency 经代理新建连接请求两次 target。connect 是第一次请求里和代理建立 TCP 连接的耗时（到代理），
// rtt 是第二次请求复用这条连接的往返（到上游），都是毫秒，测出来时至少 1。连上了代理、但请求失败时 connect 仍有值。
func latency(ctx context.Context, tr *outbound.Traffic, proxyURL, target string) (connect, rtt int64, err error) {
	client, err := proxyClient(tr, proxyURL)
	if err != nil {
		return 0, 0, err
	}
	defer client.CloseIdleConnections()
	for i := range 2 {
		var t requestTiming
		d, err := t.get(ctx, client, target)
		if c, ok := t.connectTime(); i == 0 && ok {
			connect = max(c.Milliseconds(), 1)
		}
		if err != nil {
			return connect, 0, err
		}
		if i == 1 {
			rtt = max(d.Milliseconds(), 1)
		}
	}
	return connect, rtt, nil
}

// requestTiming 用 httptrace 记下一次请求的耗时：connect 是建立 TCP 连接的耗时（配了代理时连的是代理），
// 请求本身从拿到连接算到收到响应首字节，不含建连和握手（复用连接时拿到连接是立即的）。
// 双栈地址可能并发拨号，回调会并发，加锁。connected 单独记：时钟精度低时（如 Windows）本机建连可能量出 0。
type requestTiming struct {
	mu        sync.Mutex
	dialing   map[string]time.Time
	connected bool
	connect   time.Duration
	gotConn   time.Time
	first     time.Time
}

// connectTime 返回建立 TCP 连接的耗时；这次请求没有新建连接、或没连上时 ok 为 false。
func (t *requestTiming) connectTime() (d time.Duration, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connect, t.connected
}

// get 发一次 GET 并读完响应体（让连接回到连接池），返回从拿到连接到收到响应首字节的耗时。
func (t *requestTiming) get(ctx context.Context, client *http.Client, target string) (time.Duration, error) {
	trace := &httptrace.ClientTrace{
		ConnectStart: func(_, addr string) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.dialing == nil {
				t.dialing = map[string]time.Time{}
			}
			t.dialing[addr] = time.Now()
		},
		ConnectDone: func(_, addr string, err error) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if start, ok := t.dialing[addr]; ok && err == nil && !t.connected {
				t.connected, t.connect = true, time.Since(start)
			}
		},
		GotConn: func(httptrace.GotConnInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.gotConn = time.Now()
		},
		GotFirstResponseByte: func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.first = time.Now()
		},
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if outbound.IsProxyError(err) {
			return 0, errors.New(proxyCause(err))
		}
		return 0, errors.New(unwrapURLErr(err))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<12))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("返回 HTTP %d", resp.StatusCode)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gotConn.IsZero() || t.first.Before(t.gotConn) {
		return 0, errors.New("没有测到响应时间")
	}
	return t.first.Sub(t.gotConn), nil
}

// unwrapURLErr 去掉 Go 错误里"Get "https://…": "这类前缀，只留原因（不含代理地址和密码）。
func unwrapURLErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err.Error()
}

// proxyRetests 记各代理上次因请求连不上而测试的时间。
type proxyRetests struct {
	mu sync.Mutex
	at map[int64]time.Time
}

// due 报告代理 id 现在能不能测（离上次满 proxyRetestGap），能测时记下这次。
func (p *proxyRetests) due(id int64, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if last, ok := p.at[id]; ok && now.Sub(last) < proxyRetestGap {
		return false
	}
	if p.at == nil {
		p.at = map[int64]time.Time{}
	}
	p.at[id] = now
	return true
}

// retestProxy 在请求连不上代理时（relay.EventProxyUnreachable）马上测试它，没通过的记下结果并通知（见 checkProxies），
// 之后由后台每 egressScan 重测到恢复。停用的、已经知道没通过的不测。
func (s *Service) retestProxy(id int64) {
	if !s.retests.due(id, time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), proxyRetestTimeout)
	defer cancel()
	p, err := s.store.GetProxy(ctx, s.enc, id)
	if err != nil {
		slog.WarnContext(ctx, "请求连不上代理，读取代理失败，不测试", "proxy_id", id, "err", err)
		return
	}
	if p.Status != store.StatusEnabled || p.CheckError != "" {
		return
	}
	slog.InfoContext(ctx, "请求连不上代理，马上测试", "proxy_id", id, "name", proxyLabel(p))
	s.checkProxies(ctx, []*store.Proxy{p}, true)
}

// startEgressChecks 启动后台测试：启动后 egressStartDelay 先扫一次（停机较久或升级后标成未测试的代理马上测），
// 之后每 egressScan 扫一次。
func (s *Service) startEgressChecks() {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		task := s.tasks.Get(taskProxyCheck)
		task.SetNext(time.Now().Add(egressStartDelay))
		select {
		case <-s.bgStop:
			return
		case <-time.After(egressStartDelay):
			s.recheckStaleProxies()
		}
		task.SetNext(time.Now().Add(egressScan))
		t := time.NewTicker(egressScan)
		defer t.Stop()
		for {
			select {
			case <-s.bgStop:
				return
			case <-t.C:
				s.recheckStaleProxies()
				task.SetNext(time.Now().Add(egressScan))
			}
		}
	}()
}

// recheckStaleProxies 重新测试上次没通过、或超过 egressRecheck 没测试的启用代理。测试了代理时记进运维页的后台任务：
// 代理本身没通过只写在结果说明里（代理页、体检会提示），读不了代理才算任务失败。
func (s *Service) recheckStaleProxies() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	task := s.tasks.Get(taskProxyCheck)
	proxies, err := s.store.ListProxies(ctx, s.enc)
	if err != nil {
		slog.Error("读取代理失败，跳过这次后台测试", "err", err)
		task.Begin()("", fmt.Errorf("读取代理失败：%w", err))
		return
	}
	cutoff := time.Now().Add(-egressRecheck).UnixMilli()
	var stale []*store.Proxy
	for _, p := range proxies {
		if p.Status == store.StatusEnabled && (p.CheckedAt < cutoff || p.CheckError != "") {
			stale = append(stale, p)
		}
	}
	if len(stale) > 0 {
		slog.Debug("后台测试代理", "proxies", len(stale))
		done := task.Begin()
		note := fmt.Sprintf("测试 %d 个代理", len(stale))
		if failed := s.checkProxies(ctx, stale, true); failed > 0 {
			note += fmt.Sprintf("，%d 个没通过", failed)
		}
		done(note, nil)
	}
}
