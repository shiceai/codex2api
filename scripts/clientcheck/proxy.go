package main

// 本地记录代理：只接 CONNECT。每条连接先记 ClientHello；-passthrough 时记完就断开，否则用自签 CA 的证书完成握手，
// 逐个读请求、记下来、回固定的应答（不转发）。WebSocket 升级记下后断开，CLI 会改走 HTTP。

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// observation 是记录文件（JSON Lines）的一行：一次握手（Hello 非空）或一个请求。
type observation struct {
	Conn  int64  `json:"conn"`
	Host  string `json:"host"`
	Hello string `json:"hello,omitempty"` // ClientHello 握手消息（十六进制，不含记录头）
	// 请求：方法、请求行里的目标、请求头（原始顺序和写法）、请求体（原样，可能压缩）。
	Method  string      `json:"method,omitempty"`
	Target  string      `json:"target,omitempty"`
	Headers [][2]string `json:"headers,omitempty"`
	Body    []byte      `json:"body,omitempty"`
}

// accountsCheck 是账号检查的假应答：CLI 过了这一步才发生成请求。ID 都是假的。
const accountsCheck = `{"account_ordering":["00000000-0000-4000-8000-000000000001"],"accounts":[{"account_residency_region":"no_constraint",` +
	`"account_routing_override":"NO_CONSTRAINT","account_user_id":"user-capture__00000000-0000-4000-8000-000000000001",` +
	`"account_user_role":"account-owner","can_access_with_session":true,"enable_account_switching":false,` +
	`"id":"00000000-0000-4000-8000-000000000001","is_deactivated":false,"is_fedramp_compliant_workspace":false,` +
	`"is_openai_internal":false,"is_zdr":false,"name":null,"plan_type":"plus","profile_picture_url":null,` +
	`"sso_connection_name":null,"structure":"personal","tbo_config":{"feature_flags":{},"plan_eligible":false,` +
	`"tbo_available":false,"upgrade_plan_types":["pro"],"waitlist_info":"NO_WAITLIST"},"workspace_backend_origin":"NO_CONSTRAINT"}],` +
	`"default_account_id":"00000000-0000-4000-8000-000000000001"}`

// setCookies 是假应答带的 Cookie：真上游（Cloudflare）每个应答都下发这类 Cookie，CLI 之后的请求会带上，带不带 Cookie
// 时请求头的排法不同（实抓 0.177.1：带 Cookie 时 x-codex-installation-id 在 WebSocket 握手的后面）。取值是假的。
const setCookies = "Set-Cookie: __cf_bm=clientcheck; Path=/; Domain=.chatgpt.com; Secure; HttpOnly\r\n" +
	"Set-Cookie: _cfuvid=clientcheck; Path=/; Domain=.chatgpt.com; Secure; HttpOnly\r\n"

type proxy struct {
	passthrough bool
	conns       atomic.Int64
	mu          sync.Mutex
	out         *os.File
	caCert      *x509.Certificate
	caKey       *ecdsa.PrivateKey
	leafKey     *ecdsa.PrivateKey
	leaves      sync.Map // 主机 → *tls.Certificate
}

func runProxy(args []string) error {
	fs := flag.NewFlagSet("proxy", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:18260", "监听地址")
	out := fs.String("out", "", "记录文件（JSON Lines），监听上之后才创建，可用来等代理就绪")
	caDir := fs.String("ca", "", "自签 CA 的目录（ca.pem、ca-key.pem，没有就生成）")
	passthrough := fs.Bool("passthrough", false, "只记握手就断开（不解密）")
	_ = fs.Parse(args)
	if *out == "" || *caDir == "" {
		return errors.New("proxy: 要给 -out 和 -ca")
	}
	p := &proxy{passthrough: *passthrough}
	var err error
	if p.caCert, p.caKey, err = loadOrCreateCA(*caDir); err != nil {
		return err
	}
	if p.leafKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	if p.out, err = os.Create(*out); err != nil {
		return err
	}
	log.Printf("clientcheck proxy %s passthrough=%v", *listen, *passthrough)
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go p.handle(c)
	}
}

func (p *proxy) record(o observation) {
	b, _ := json.Marshal(o)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.out.Write(append(b, '\n'))
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(b []byte) (int, error) { return c.r.Read(b) }

func (p *proxy) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Minute))
	id := p.conns.Add(1)
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil || req.Method != http.MethodConnect {
		return
	}
	host, _, err := net.SplitHostPort(req.Host)
	if err != nil {
		host = req.Host
	}
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	msg, err := peekHello(br)
	if err != nil {
		log.Printf("conn %d %s: %v", id, host, err)
		return
	}
	p.record(observation{Conn: id, Host: host, Hello: hex.EncodeToString(msg)})
	if p.passthrough {
		return
	}
	tc := tls.Server(&bufConn{Conn: c, r: br}, &tls.Config{
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if chi.ServerName != "" {
				return p.leaf(chi.ServerName)
			}
			return p.leaf(host)
		},
	})
	if err := tc.Handshake(); err != nil {
		log.Printf("conn %d %s: handshake: %v", id, host, err)
		return
	}
	p.serve(tc, id, host)
}

// serve 逐个读请求：记下来，账号检查回假应答，其余回 403；WebSocket 升级记下后断开。
func (p *proxy) serve(c net.Conn, id int64, host string) {
	br := bufio.NewReaderSize(c, 64<<10)
	for {
		head := peekHead(br)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		body, _ := io.ReadAll(io.LimitReader(req.Body, 32<<20))
		p.record(observation{Conn: id, Host: host, Method: req.Method, Target: req.RequestURI, Headers: rawHeaders(head), Body: body})
		if strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
			return
		}
		status, resp := "403 Forbidden", `{"error":"blocked_by_clientcheck"}`
		if host == "chatgpt.com" && req.URL.Path == "/backend-api/wham/accounts/check" {
			status, resp = "200 OK", accountsCheck
		}
		if _, err := fmt.Fprintf(c, "HTTP/1.1 %s\r\n%sContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", status, setCookies, len(resp), resp); err != nil {
			return
		}
	}
}

// peekHello 从连接开头读出完整的 ClientHello 握手消息（可能跨多条 TLS 记录），不消费数据。
func peekHello(br *bufio.Reader) ([]byte, error) {
	var msg []byte
	off := 0
	for {
		hdr, err := br.Peek(off + 5)
		if err != nil {
			return nil, err
		}
		h := hdr[off:]
		if h[0] != 0x16 {
			return nil, fmt.Errorf("not a TLS handshake record (0x%02x)", h[0])
		}
		n := int(binary.BigEndian.Uint16(h[3:5]))
		rec, err := br.Peek(off + 5 + n)
		if err != nil {
			return nil, err
		}
		msg = append(msg, rec[off+5:]...)
		off += 5 + n
		if len(msg) >= 4 {
			if want := 4 + (int(msg[1])<<16 | int(msg[2])<<8 | int(msg[3])); len(msg) >= want {
				if msg[0] != 1 {
					return nil, errors.New("first handshake message is not ClientHello")
				}
				return msg[:want], nil
			}
		}
	}
}

// peekHead 读出（不消费）下一个请求的请求行和请求头，保留原始顺序和写法；读不到完整请求头时返回 nil。
func peekHead(br *bufio.Reader) []byte {
	for n := 1; ; {
		b, err := br.Peek(n)
		if i := bytes.Index(b, []byte("\r\n\r\n")); i >= 0 {
			return append([]byte(nil), b[:i+4]...)
		}
		if err != nil {
			return nil
		}
		if n < br.Buffered() {
			n = br.Buffered()
		} else {
			n++
		}
	}
}

// rawHeaders 把原始请求头拆成名字、取值（去掉请求行）。
func rawHeaders(head []byte) [][2]string {
	lines := strings.Split(strings.TrimSuffix(string(head), "\r\n\r\n"), "\r\n")
	var out [][2]string
	for _, l := range lines[min(1, len(lines)):] {
		k, v, _ := strings.Cut(l, ":")
		out = append(out, [2]string{k, strings.TrimLeft(v, " \t")})
	}
	return out
}

func (p *proxy) leaf(host string) (*tls.Certificate, error) {
	if c, ok := p.leaves.Load(host); ok {
		return c.(*tls.Certificate), nil
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{host},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, &p.leafKey.PublicKey, p.caKey)
	if err != nil {
		return nil, err
	}
	cert := &tls.Certificate{Certificate: [][]byte{der, p.caCert.Raw}, PrivateKey: p.leafKey}
	p.leaves.Store(host, cert)
	return cert, nil
}

// loadOrCreateCA 读目录里的自签 CA，没有就生成一个（只用于这次离线核对）。
func loadOrCreateCA(dir string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certPath, keyPath := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca-key.pem")
	if cb, err := os.ReadFile(certPath); err == nil {
		kb, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, nil, err
		}
		cblk, kblk := pemBlock(cb), pemBlock(kb)
		if cblk == nil || kblk == nil {
			return nil, nil, errors.New("bad CA files")
		}
		cert, err := x509.ParseCertificate(cblk)
		if err != nil {
			return nil, nil, err
		}
		key, err := x509.ParseECPrivateKey(kblk)
		return cert, key, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "codex2api clientcheck CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(keyPath, pemEncode("EC PRIVATE KEY", kder), 0o600); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(certPath, pemEncode("CERTIFICATE", der), 0o644); err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return cert, key, err
}
