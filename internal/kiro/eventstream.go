package kiro

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// AWS event-stream 二进制帧：
//
//	总长度(4) | 头长度(4) | 前导 CRC32(4) | 头 | 载荷 | 消息 CRC32(4)
//
// 长度是大端；前导 CRC 覆盖前 8 字节，消息 CRC 覆盖除自身外的全部字节（CRC32 IEEE）。
// 头是若干个：名字长度(1) | 名字 | 值类型(1) | 值。Kiro 用到的头都是字符串（类型 7：长度(2) | 内容）。

const (
	preludeLen     = 12
	minFrameLen    = preludeLen + 4
	maxFrameLen    = 16 << 20 // 单帧上限，防止错乱的长度字段让我们一次分配过多内存
	headerTypeStr  = 7
	headerTypeByte = 6
)

// frame 是解出的一帧：字符串头和载荷。
type frame struct {
	headers map[string]string
	payload []byte
}

func (f frame) messageType() string { return f.headers[":message-type"] }
func (f frame) eventType() string   { return f.headers[":event-type"] }

// errBadFrame 表示帧格式错误或 CRC 不对，流已经错位，不能继续读。
var errBadFrame = errors.New("kiro: malformed event-stream frame")

// frameReader 从上游响应体里逐帧读取。
type frameReader struct {
	r *bufio.Reader
}

func newFrameReader(r io.Reader) *frameReader {
	return &frameReader{r: bufio.NewReaderSize(r, 32<<10)}
}

// next 读下一帧。流正常结束返回 io.EOF；帧中途断开返回 io.ErrUnexpectedEOF；格式错误返回包装了 errBadFrame 的错误。
func (fr *frameReader) next() (frame, error) {
	var prelude [preludeLen]byte
	if _, err := io.ReadFull(fr.r, prelude[:]); err != nil {
		return frame{}, err // 一个字节都没读到时是 io.EOF
	}
	total := binary.BigEndian.Uint32(prelude[0:4])
	headersLen := binary.BigEndian.Uint32(prelude[4:8])
	if crc32.ChecksumIEEE(prelude[:8]) != binary.BigEndian.Uint32(prelude[8:12]) {
		return frame{}, fmt.Errorf("%w: prelude checksum mismatch", errBadFrame)
	}
	if total < minFrameLen || total > maxFrameLen || uint64(headersLen) > uint64(total)-minFrameLen {
		return frame{}, fmt.Errorf("%w: length %d, headers %d", errBadFrame, total, headersLen)
	}
	buf := make([]byte, total)
	copy(buf, prelude[:])
	if _, err := io.ReadFull(fr.r, buf[preludeLen:]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return frame{}, err
	}
	if crc32.ChecksumIEEE(buf[:total-4]) != binary.BigEndian.Uint32(buf[total-4:]) {
		return frame{}, fmt.Errorf("%w: message checksum mismatch", errBadFrame)
	}
	headers, err := parseHeaders(buf[preludeLen : preludeLen+headersLen])
	if err != nil {
		return frame{}, err
	}
	return frame{headers: headers, payload: buf[preludeLen+headersLen : total-4]}, nil
}

// parseHeaders 解析头，只保留字符串类型的值，其它类型按长度跳过。
func parseHeaders(b []byte) (map[string]string, error) {
	h := map[string]string{}
	for len(b) > 0 {
		n := int(b[0])
		if n == 0 || len(b) < 1+n+1 {
			return nil, fmt.Errorf("%w: header name", errBadFrame)
		}
		name := string(b[1 : 1+n])
		typ := b[1+n]
		b = b[2+n:]
		var size int
		switch typ {
		case 0, 1: // true、false
			size = 0
		case 2: // byte
			size = 1
		case 3: // short
			size = 2
		case 4: // int
			size = 4
		case 5, 8: // long、timestamp
			size = 8
		case 9: // uuid
			size = 16
		case headerTypeByte, headerTypeStr:
			if len(b) < 2 {
				return nil, fmt.Errorf("%w: header %s length", errBadFrame, name)
			}
			l := int(binary.BigEndian.Uint16(b))
			if len(b) < 2+l {
				return nil, fmt.Errorf("%w: header %s value", errBadFrame, name)
			}
			if typ == headerTypeStr {
				h[name] = string(b[2 : 2+l])
			}
			b = b[2+l:]
			continue
		default:
			return nil, fmt.Errorf("%w: header %s type %d", errBadFrame, name, typ)
		}
		if len(b) < size {
			return nil, fmt.Errorf("%w: header %s value", errBadFrame, name)
		}
		b = b[size:]
	}
	return h, nil
}

// encodeFrame 编一帧，头都按字符串写。测试和模拟上游用。
func encodeFrame(headers [][2]string, payload []byte) []byte {
	var hb []byte
	for _, kv := range headers {
		hb = append(hb, byte(len(kv[0])))
		hb = append(hb, kv[0]...)
		hb = append(hb, headerTypeStr)
		hb = binary.BigEndian.AppendUint16(hb, uint16(len(kv[1])))
		hb = append(hb, kv[1]...)
	}
	total := preludeLen + len(hb) + len(payload) + 4
	out := make([]byte, 0, total)
	out = binary.BigEndian.AppendUint32(out, uint32(total))
	out = binary.BigEndian.AppendUint32(out, uint32(len(hb)))
	out = binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out[:8]))
	out = append(out, hb...)
	out = append(out, payload...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out))
}

// EncodeEvent 编一个事件帧（:message-type event），模拟上游和测试用。
func EncodeEvent(eventType string, payload []byte) []byte {
	return encodeFrame([][2]string{
		{":event-type", eventType},
		{":content-type", "application/json"},
		{":message-type", "event"},
	}, payload)
}

// EncodeException 编一个异常帧（:message-type exception），模拟上游和测试用。
func EncodeException(exceptionType string, payload []byte) []byte {
	return encodeFrame([][2]string{
		{":exception-type", exceptionType},
		{":content-type", "application/json"},
		{":message-type", "exception"},
	}, payload)
}
