package kiro

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"testing"
)

func crc32IEEE(b []byte) uint32 { return crc32.ChecksumIEEE(b) }

// 编码再解码得到原来的头和载荷；字符串以外类型的头按长度跳过；流正常结束返回 io.EOF。
func TestFrameRoundTrip(t *testing.T) {
	var stream bytes.Buffer
	stream.Write(EncodeEvent("assistantResponseEvent", []byte(`{"content":"你好"}`)))
	stream.Write(EncodeException("ThrottlingException", []byte(`{"message":"slow down"}`)))

	// 手工拼一帧带 int、bool、uuid 头的，确认能跳过。
	var hb []byte
	hb = append(hb, 4)
	hb = append(hb, "flag"...)
	hb = append(hb, 0) // true
	hb = append(hb, 3)
	hb = append(hb, "num"...)
	hb = append(hb, 4)
	hb = binary.BigEndian.AppendUint32(hb, 42)
	hb = append(hb, 2)
	hb = append(hb, "id"...)
	hb = append(hb, 9)
	hb = append(hb, make([]byte, 16)...)
	raw := encodeFrame([][2]string{{":message-type", "event"}}, []byte("x"))
	stream.Write(rebuild(hb, raw)) // 自定义头插在字符串头前面

	fr := newFrameReader(&stream)
	f, err := fr.next()
	if err != nil || f.messageType() != "event" || f.eventType() != "assistantResponseEvent" || string(f.payload) != `{"content":"你好"}` {
		t.Fatalf("第一帧：%+v %v", f, err)
	}
	f, err = fr.next()
	if err != nil || f.messageType() != "exception" || f.headers[":exception-type"] != "ThrottlingException" {
		t.Fatalf("第二帧：%+v %v", f, err)
	}
	f, err = fr.next()
	if err != nil || f.messageType() != "event" || string(f.payload) != "x" || len(f.headers) != 1 {
		t.Fatalf("第三帧：%+v %v", f, err)
	}
	if _, err := fr.next(); !errors.Is(err, io.EOF) {
		t.Fatalf("结束应为 io.EOF：%v", err)
	}
}

// rebuild 在 raw 帧的头前面加上 extra 头，重算长度和 CRC。
func rebuild(extra, raw []byte) []byte {
	headersLen := binary.BigEndian.Uint32(raw[4:8])
	headers := append(append([]byte{}, extra...), raw[preludeLen:preludeLen+headersLen]...)
	payload := raw[preludeLen+headersLen : len(raw)-4]
	total := preludeLen + len(headers) + len(payload) + 4
	out := binary.BigEndian.AppendUint32(nil, uint32(total))
	out = binary.BigEndian.AppendUint32(out, uint32(len(headers)))
	out = binary.BigEndian.AppendUint32(out, crc32IEEE(out[:8]))
	out = append(out, headers...)
	out = append(out, payload...)
	return binary.BigEndian.AppendUint32(out, crc32IEEE(out))
}

// CRC 不对、长度字段离谱时报格式错误；帧中途断开报 io.ErrUnexpectedEOF。
func TestFrameErrors(t *testing.T) {
	good := EncodeEvent("assistantResponseEvent", []byte(`{"content":"hi"}`))

	bad := append([]byte{}, good...)
	bad[len(bad)-1] ^= 0xff
	if _, err := newFrameReader(bytes.NewReader(bad)).next(); !errors.Is(err, errBadFrame) {
		t.Fatalf("消息 CRC 不对应报格式错误：%v", err)
	}
	bad = append([]byte{}, good...)
	bad[9] ^= 0xff
	if _, err := newFrameReader(bytes.NewReader(bad)).next(); !errors.Is(err, errBadFrame) {
		t.Fatalf("前导 CRC 不对应报格式错误：%v", err)
	}
	huge := binary.BigEndian.AppendUint32(nil, maxFrameLen+1)
	huge = binary.BigEndian.AppendUint32(huge, 0)
	huge = binary.BigEndian.AppendUint32(huge, crc32IEEE(huge[:8]))
	if _, err := newFrameReader(bytes.NewReader(huge)).next(); !errors.Is(err, errBadFrame) {
		t.Fatalf("超长帧应报格式错误：%v", err)
	}
	if _, err := newFrameReader(bytes.NewReader(good[:len(good)-5])).next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("帧中途断开应报 io.ErrUnexpectedEOF：%v", err)
	}
}
