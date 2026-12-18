package videoread

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/shiceai/codex2api/internal/convert"
)

// setRaw 把 data（JSON 对象）里 path（gjson 的点路径，键里没有特殊字符）处的值换成 value（JSON），其余字节不动；没有
// 这个键时加在上一级对象的末尾。上一级不是对象、位置对不上时 ok 为 false，data 原样返回。
func setRaw(data []byte, path string, value []byte) (out []byte, ok bool) {
	if v := gjson.GetBytes(data, path); v.Exists() {
		end := v.Index + len(v.Raw)
		if v.Index <= 0 || end > len(data) || !bytes.Equal(data[v.Index:end], []byte(v.Raw)) {
			return data, false
		}
		out = make([]byte, 0, len(data)-len(v.Raw)+len(value))
		out = append(append(out, data[:v.Index]...), value...)
		return append(out, data[end:]...), true
	}
	parent, key := "", path
	if i := strings.LastIndexByte(path, '.'); i >= 0 {
		parent, key = path[:i], path[i+1:]
	}
	start, raw := 0, data
	if parent != "" {
		p := gjson.GetBytes(data, parent)
		if !p.IsObject() || p.Index <= 0 || p.Index+len(p.Raw) > len(data) ||
			!bytes.Equal(data[p.Index:p.Index+len(p.Raw)], []byte(p.Raw)) {
			return data, false
		}
		start, raw = p.Index, []byte(p.Raw)
	}
	closing := bytes.LastIndexByte(raw, '}')
	if closing < 0 {
		return data, false
	}
	at := start + closing
	// 上一级对象为空（"{" 和 "}" 之间只有空白）时不加逗号。
	inner := bytes.TrimSpace(raw[:closing])
	empty := len(inner) > 0 && inner[len(inner)-1] == '{'
	out = make([]byte, 0, len(data)+len(key)+len(value)+4)
	out = append(out, data[:at]...)
	if !empty {
		out = append(out, ',')
	}
	out = append(append(append(out, convert.Marshal(key)...), ':'), value...)
	return append(out, data[at:]...), true
}

// set 同 setRaw，失败时原样返回。
func set(data []byte, path string, value []byte) []byte {
	out, _ := setRaw(data, path, value)
	return out
}

func setString(data []byte, path, value string) []byte {
	return set(data, path, convert.Marshal(value))
}

func setInt(data []byte, path string, value int64) []byte {
	return set(data, path, []byte(strconv.FormatInt(value, 10)))
}
