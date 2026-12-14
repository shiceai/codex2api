package clientshape

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
)

// Table 是核对表：流水线核对过请求形态的官方 CLI 版本，各自记着核对时的形态摘要（Shape.ID）。适配只声明形态摘要和
// 自己一致的版本。
type Table struct {
	Versions []Entry `json:"versions"`
}

// Entry 是核对表的一条：版本和核对时的形态摘要。
type Entry struct {
	Version string `json:"version"`
	Shape   string `json:"shape"`
}

// TableMax 是核对表最多留几条，TableBytes 是核对表文件的大小上限。
const (
	TableMax   = 100
	TableBytes = 64 << 10
)

var shapeIDRe = regexp.MustCompile(`^[0-9a-f]{12}$`)

// ParseTable 读核对表并校验：有 1～TableMax 条，版本是正式版（见 ParseVersion）、不重复，摘要是 12 位小写十六进制。
func ParseTable(raw []byte) (Table, error) {
	if len(raw) > TableBytes {
		return Table{}, fmt.Errorf("clientshape: table over %d bytes", TableBytes)
	}
	var t Table
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return Table{}, fmt.Errorf("clientshape: table: %w", err)
	}
	if len(t.Versions) == 0 || len(t.Versions) > TableMax {
		return Table{}, fmt.Errorf("clientshape: table has %d versions", len(t.Versions))
	}
	seen := map[string]bool{}
	for _, e := range t.Versions {
		if _, ok := ParseVersion(e.Version); !ok {
			return Table{}, fmt.Errorf("clientshape: table version %q", e.Version)
		}
		if !shapeIDRe.MatchString(e.Shape) {
			return Table{}, fmt.Errorf("clientshape: table shape %q", e.Shape)
		}
		if seen[e.Version] {
			return Table{}, fmt.Errorf("clientshape: table version %q twice", e.Version)
		}
		seen[e.Version] = true
	}
	return t, nil
}

// Newest 返回形态摘要是 id 的最新版本，没有时为空串。
func (t Table) Newest(id string) string {
	newest := ""
	for _, e := range t.Versions {
		if e.Shape == id && (newest == "" || Newer(e.Version, newest)) {
			newest = e.Version
		}
	}
	return newest
}

// Has 报告形态摘要是 id 的版本里有没有 version。
func (t Table) Has(version, id string) bool {
	return slices.Contains(t.Versions, Entry{Version: version, Shape: id})
}

// Add 记下一个核对过的版本：已经有了返回 false。按版本从新到旧排，只留最新的 keep 条。
func (t *Table) Add(version, id string, keep int) bool {
	if slices.ContainsFunc(t.Versions, func(e Entry) bool { return e.Version == version }) {
		return false
	}
	t.Versions = append(t.Versions, Entry{Version: version, Shape: id})
	slices.SortStableFunc(t.Versions, func(a, b Entry) int {
		switch {
		case Newer(a.Version, b.Version):
			return -1
		case Newer(b.Version, a.Version):
			return 1
		}
		return 0
	})
	if len(t.Versions) > keep {
		t.Versions = t.Versions[:keep]
	}
	return true
}

// Format 写出核对表（缩进两格、以换行结尾）。
func (t Table) Format() []byte {
	b, _ := json.MarshalIndent(t, "", "  ")
	return append(b, '\n')
}
