package outbound

// rustls（0.23）每次握手都用一个随机的 16 位种子打乱 ClientHello 的扩展顺序：有位置要求的扩展（ECH 外层扩展列表、ECH、
// PSK，标准要求在最后）除外，其余按 low_quality_integer_hash(种子<<16 | 扩展类型) 从小到大排（rustls
// msgs/handshake.rs 的 order_insensitive_extensions_in_random_order）。复刻 rustls 的握手时每条连接也要换一个种子重排，
// 否则扩展顺序（进而 JA3）每次都一样，和真的 rustls 不同。JA4 先把扩展排序再算，不受影响。

import (
	"encoding/binary"
	"math/rand/v2"
	"slices"
)

// rustlsTail 是 rustls 不打乱、按这个顺序放在最后的扩展。
var rustlsTail = []uint16{
	0xfd00, // ECH 外层扩展列表
	0xfe0d, // ECH
	41,     // PSK
}

// rustlsHash 是 rustls 的 low_quality_integer_hash（32 位整数哈希，回绕运算）。
func rustlsHash(x uint32) uint32 {
	x = x + 0x7ed55d16 + x<<12
	x = x ^ 0xc761c23c ^ x>>19
	x = x + 0x165667b1 + x<<5
	x = (x + 0xd3a2646c) ^ x<<9
	x = x + 0xfd7046c5 + x<<3
	x = x ^ 0xb55a4f09 ^ x>>16
	return x
}

// rustlsShuffle 返回 raw（含 5 字节记录头的 ClientHello）用新的随机种子按 rustls 规则重排扩展后的副本。
func rustlsShuffle(raw []byte) ([]byte, bool) {
	return rustlsReorder(raw, uint16(rand.Uint32()))
}

// rustlsReorder 返回 raw 按 seed 重排扩展后的副本，其余字节不变（长度也不变）。解析不了（不是单条记录里的一个
// ClientHello、长度对不上）时 ok 为 false。
func rustlsReorder(raw []byte, seed uint16) (out []byte, ok bool) {
	start, ok := extensionsStart(raw)
	if !ok {
		return nil, false
	}
	type ext struct {
		typ  uint16
		data []byte // 整个扩展：类型、长度和内容
	}
	var movable, tail []ext
	for p := start; p < len(raw); {
		if p+4 > len(raw) {
			return nil, false
		}
		n := 4 + int(binary.BigEndian.Uint16(raw[p+2:]))
		if p+n > len(raw) {
			return nil, false
		}
		e := ext{typ: binary.BigEndian.Uint16(raw[p:]), data: raw[p : p+n]}
		if slices.Contains(rustlsTail, e.typ) {
			tail = append(tail, e)
		} else {
			movable = append(movable, e)
		}
		p += n
	}
	slices.SortStableFunc(movable, func(a, b ext) int {
		ka, kb := rustlsHash(uint32(seed)<<16|uint32(a.typ)), rustlsHash(uint32(seed)<<16|uint32(b.typ))
		switch {
		case ka < kb:
			return -1
		case ka > kb:
			return 1
		}
		return 0
	})
	slices.SortStableFunc(tail, func(a, b ext) int {
		return slices.Index(rustlsTail, a.typ) - slices.Index(rustlsTail, b.typ)
	})
	out = make([]byte, start, len(raw))
	copy(out, raw[:start])
	for _, e := range append(movable, tail...) {
		out = append(out, e.data...)
	}
	return out, true
}

// extensionsStart 返回 raw（含 5 字节记录头的 ClientHello）里第一个扩展的位置，并核对记录、握手、扩展块的长度都恰好
// 到 raw 末尾。
func extensionsStart(raw []byte) (int, bool) {
	if len(raw) < 5+4+2+32+1 || raw[0] != 0x16 || raw[5] != 0x01 {
		return 0, false
	}
	if int(binary.BigEndian.Uint16(raw[3:])) != len(raw)-5 {
		return 0, false
	}
	if int(raw[6])<<16|int(raw[7])<<8|int(raw[8]) != len(raw)-9 {
		return 0, false
	}
	p := 9 + 2 + 32 // 握手头、版本、随机数
	p += 1 + int(raw[p])
	if p+2 > len(raw) {
		return 0, false
	}
	p += 2 + int(binary.BigEndian.Uint16(raw[p:]))
	if p+1 > len(raw) {
		return 0, false
	}
	p += 1 + int(raw[p])
	if p+2 > len(raw) || int(binary.BigEndian.Uint16(raw[p:])) != len(raw)-p-2 {
		return 0, false
	}
	return p + 2, true
}
