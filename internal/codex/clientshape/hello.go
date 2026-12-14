package clientshape

// ClientHello 的解析、JA4 和归一：随连接变化的随机数、会话 ID、密钥、填充等只记长度，客户端每条连接打乱扩展顺序时
// （rustls）按类型排序，同一个客户端每次握手归一后相同。

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Hello 是归一后的 ClientHello。
type Hello struct {
	JA4         string   `json:"ja4"`
	Version     string   `json:"legacy_version"`
	SessionID   int      `json:"session_id_len"`
	Ciphers     []string `json:"ciphers"`
	Compression string   `json:"compression"`
	// Shuffled 为真时扩展按类型排了序：客户端每条连接打乱扩展顺序（rustls），原顺序不比。
	Shuffled   bool        `json:"shuffled,omitempty"`
	Extensions []Extension `json:"extensions"`
}

// Extension 是一个扩展：类型（十六进制和名字）和内容（十六进制；随连接变化的只记长度或密钥的组和长度）。
type Extension struct {
	Type string `json:"type"`
	Data string `json:"data"`
}

type rawExt struct {
	typ  uint16
	data []byte
}

type hello struct {
	legacyVersion uint16
	sessionIDLen  int
	ciphers       []uint16
	compression   []byte
	exts          []rawExt
	sni           string
	alpn          []string
	versions      []uint16
	sigAlgs       []uint16
}

// Records 从 TLS 记录（一条或多条，含 5 字节记录头）里取出 ClientHello 握手消息（从类型 0x01 开始）。
func Records(raw []byte) ([]byte, error) {
	var msg []byte
	for len(raw) > 0 {
		if len(raw) < 5 || raw[0] != 0x16 {
			return nil, errors.New("clientshape: not a TLS handshake record")
		}
		n := int(binary.BigEndian.Uint16(raw[3:5]))
		if len(raw) < 5+n {
			return nil, errors.New("clientshape: truncated TLS record")
		}
		msg = append(msg, raw[5:5+n]...)
		raw = raw[5+n:]
	}
	if len(msg) < 4 || msg[0] != 1 {
		return nil, errors.New("clientshape: not a ClientHello")
	}
	if want := 4 + (int(msg[1])<<16 | int(msg[2])<<8 | int(msg[3])); len(msg) != want {
		return nil, fmt.Errorf("clientshape: ClientHello is %d bytes, header says %d", len(msg), want)
	}
	return msg, nil
}

func parse(msg []byte) (*hello, error) {
	bad := errors.New("clientshape: malformed ClientHello")
	if len(msg) < 4 || msg[0] != 1 {
		return nil, bad
	}
	b := msg[4:]
	if len(b) < 2+32+1 {
		return nil, bad
	}
	h := &hello{legacyVersion: binary.BigEndian.Uint16(b)}
	b = b[34:]
	h.sessionIDLen = int(b[0])
	if len(b) < 1+h.sessionIDLen+2 {
		return nil, bad
	}
	b = b[1+h.sessionIDLen:]
	n := int(binary.BigEndian.Uint16(b))
	if len(b) < 2+n+1 {
		return nil, bad
	}
	h.ciphers = u16list(b[2 : 2+n])
	b = b[2+n:]
	cn := int(b[0])
	if len(b) < 1+cn {
		return nil, bad
	}
	h.compression = b[1 : 1+cn]
	b = b[1+cn:]
	if len(b) == 0 {
		return h, nil
	}
	if len(b) < 2 || int(binary.BigEndian.Uint16(b)) != len(b)-2 {
		return nil, bad
	}
	for b = b[2:]; len(b) > 0; {
		if len(b) < 4 {
			return nil, bad
		}
		typ := binary.BigEndian.Uint16(b)
		l := int(binary.BigEndian.Uint16(b[2:]))
		if len(b) < 4+l {
			return nil, bad
		}
		h.exts = append(h.exts, rawExt{typ, b[4 : 4+l]})
		h.decode(typ, b[4:4+l])
		b = b[4+l:]
	}
	return h, nil
}

func u16list(b []byte) []uint16 {
	out := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		out = append(out, binary.BigEndian.Uint16(b[i:]))
	}
	return out
}

func (h *hello) decode(typ uint16, d []byte) {
	switch typ {
	case 0: // server_name
		if len(d) >= 5 {
			if l := int(binary.BigEndian.Uint16(d[3:])); len(d) >= 5+l {
				h.sni = string(d[5 : 5+l])
			}
		}
	case 16: // ALPN
		if len(d) >= 2 {
			for p := d[2:]; len(p) > 0 && len(p) >= 1+int(p[0]); p = p[1+int(p[0]):] {
				h.alpn = append(h.alpn, string(p[1:1+int(p[0])]))
			}
		}
	case 43: // supported_versions
		if len(d) >= 1 {
			h.versions = u16list(d[1:])
		}
	case 13: // signature_algorithms
		if len(d) >= 2 {
			h.sigAlgs = u16list(d[2:])
		}
	}
}

func isGREASE(v uint16) bool { return v&0x0f0f == 0x0a0a && v>>8 == v&0xff }

func hex4(vs []uint16, skip func(uint16) bool) []string {
	var out []string
	for _, v := range vs {
		if isGREASE(v) || (skip != nil && skip(v)) {
			continue
		}
		out = append(out, fmt.Sprintf("%04x", v))
	}
	return out
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func (h *hello) extTypes() []uint16 {
	out := make([]uint16, len(h.exts))
	for i, e := range h.exts {
		out[i] = e.typ
	}
	return out
}

// ja4 按 FoxIO 的定义算 JA4（TCP 上的 TLS）。
func (h *hello) ja4() string {
	ver := h.legacyVersion
	for _, v := range h.versions {
		if !isGREASE(v) && v > ver {
			ver = v
		}
	}
	vs := map[uint16]string{0x0304: "13", 0x0303: "12", 0x0302: "11", 0x0301: "10", 0x0300: "s3"}[ver]
	if vs == "" {
		vs = "00"
	}
	sni := "i"
	if h.sni != "" {
		sni = "d"
	}
	ciphers := hex4(h.ciphers, nil)
	exts := hex4(h.extTypes(), nil)
	alpn := "00"
	if len(h.alpn) > 0 && h.alpn[0] != "" {
		a := h.alpn[0]
		first, last := a[0], a[len(a)-1]
		if isAlnum(first) && isAlnum(last) {
			alpn = string([]byte{first, last})
		} else {
			hx := hex.EncodeToString([]byte(a))
			alpn = string([]byte{hx[0], hx[len(hx)-1]})
		}
	}
	a := fmt.Sprintf("t%s%s%02d%02d%s", vs, sni, min(len(ciphers), 99), min(len(exts), 99), alpn)
	sorted := func(s []string) []string { c := slices.Clone(s); sort.Strings(c); return c }
	cb := strings.Join(sorted(ciphers), ",")
	ec := strings.Join(sorted(hex4(h.extTypes(), func(v uint16) bool { return v == 0 || v == 16 })), ",")
	if sa := hex4(h.sigAlgs, nil); len(sa) > 0 {
		ec += "_" + strings.Join(sa, ",")
	}
	hash := func(s string) string {
		if s == "" {
			return "000000000000"
		}
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])[:12]
	}
	return a + "_" + hash(cb) + "_" + hash(ec)
}

// JA4 算 ClientHello 握手消息（从类型 0x01 开始，不含记录头）的 JA4。
func JA4(msg []byte) (string, error) {
	h, err := parse(msg)
	if err != nil {
		return "", err
	}
	return h.ja4(), nil
}

// ExtensionOrder 返回 ClientHello 握手消息里扩展的类型，按出现顺序。
func ExtensionOrder(msg []byte) ([]uint16, error) {
	h, err := parse(msg)
	if err != nil {
		return nil, err
	}
	return h.extTypes(), nil
}

var extNames = map[uint16]string{
	0: "server_name", 5: "status_request", 10: "supported_groups", 11: "ec_point_formats", 13: "signature_algorithms",
	16: "alpn", 18: "signed_certificate_timestamp", 21: "padding", 22: "encrypt_then_mac", 23: "extended_master_secret",
	27: "compress_certificate", 28: "record_size_limit", 34: "delegated_credentials", 35: "session_ticket",
	41: "pre_shared_key", 42: "early_data", 43: "supported_versions", 44: "cookie", 45: "psk_key_exchange_modes",
	49: "post_handshake_auth", 50: "signature_algorithms_cert", 51: "key_share", 17513: "application_settings_old",
	17613: "application_settings", 65037: "encrypted_client_hello", 65281: "renegotiation_info",
}

// lengthOnly 是内容随连接变化的扩展：填充、会话票据、预共享密钥、ECH，只记长度。
var lengthOnly = map[uint16]bool{21: true, 35: true, 41: true, 65037: true}

// Normalize 把 ClientHello 握手消息归一成 Hello。shuffled 为真时扩展按类型排序（客户端每条连接打乱扩展顺序时用）。
func Normalize(msg []byte, shuffled bool) (Hello, error) {
	h, err := parse(msg)
	if err != nil {
		return Hello{}, err
	}
	out := Hello{
		JA4:         h.ja4(),
		Version:     fmt.Sprintf("%04x", h.legacyVersion),
		SessionID:   h.sessionIDLen,
		Ciphers:     hex4(h.ciphers, nil),
		Compression: hex.EncodeToString(h.compression),
		Shuffled:    shuffled,
	}
	exts := slices.Clone(h.exts)
	if shuffled {
		slices.SortStableFunc(exts, func(a, b rawExt) int { return int(a.typ) - int(b.typ) })
	}
	for _, e := range exts {
		typ := fmt.Sprintf("%04x", e.typ)
		if isGREASE(e.typ) {
			typ = "grease"
		} else if name := extNames[e.typ]; name != "" {
			typ += " " + name
		}
		out.Extensions = append(out.Extensions, Extension{Type: typ, Data: extData(e)})
	}
	return out, nil
}

// extData 写扩展内容：key_share 只记各组和密钥长度，lengthOnly 的只记长度，其余照原样（十六进制）。
func extData(e rawExt) string {
	switch {
	case e.typ == 51:
		var parts []string
		if len(e.data) >= 2 {
			for p := e.data[2:]; len(p) >= 4; {
				l := int(binary.BigEndian.Uint16(p[2:]))
				parts = append(parts, fmt.Sprintf("%04x/%d", binary.BigEndian.Uint16(p), l))
				if len(p) < 4+l {
					break
				}
				p = p[4+l:]
			}
		}
		return "shares=" + strings.Join(parts, ",")
	case lengthOnly[e.typ]:
		return fmt.Sprintf("len=%d", len(e.data))
	}
	return hex.EncodeToString(e.data)
}
