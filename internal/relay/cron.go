package relay

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Cron 是一条五段 cron 表达式（分 时 日 月 周），定时开窗用。写法同 Vixie cron：每段是逗号分隔的 *、数字、范围 a-b，
// 都可以带步长 /n（单个数字带步长表示从它到最大值）；周日是 0 或 7；日和周都限定了（都不以 * 开头）时满足其一即可，
// 否则都要满足。不支持月份、星期的英文名和 @daily 这类简写。
type Cron struct {
	minute, hour, dom, month, dow uint64 // 位图：第 n 位为 1 表示取值 n 匹配
	domStar, dowStar              bool
}

// cronField 是一段的取值范围。
type cronField struct {
	name     string
	min, max int
}

var cronFields = [5]cronField{{"分", 0, 59}, {"时", 0, 23}, {"日", 1, 31}, {"月", 1, 12}, {"周", 0, 7}}

// cronExprMax 是一条表达式的长度上限。
const cronExprMax = 255

// ParseCron 解析一条五段 cron 表达式，写法见 Cron。
func ParseCron(expr string) (Cron, error) {
	if len(expr) > cronExprMax {
		return Cron{}, errors.New("表达式太长")
	}
	parts := strings.Fields(expr)
	if len(parts) != 5 {
		return Cron{}, errors.New("要有 5 段：分 时 日 月 周")
	}
	var bits [5]uint64
	for i, f := range cronFields {
		b, err := parseCronField(parts[i], f)
		if err != nil {
			return Cron{}, err
		}
		bits[i] = b
	}
	// 周日的 7 并到 0。
	if bits[4]&(1<<7) != 0 {
		bits[4] = bits[4]&^(1<<7) | 1
	}
	return Cron{minute: bits[0], hour: bits[1], dom: bits[2], month: bits[3], dow: bits[4],
		domStar: strings.HasPrefix(parts[2], "*"), dowStar: strings.HasPrefix(parts[4], "*")}, nil
}

func parseCronField(s string, f cronField) (uint64, error) {
	var bits uint64
	for _, item := range strings.Split(s, ",") {
		rng, step := item, 1
		if i := strings.IndexByte(item, '/'); i >= 0 {
			n, err := strconv.Atoi(item[i+1:])
			if err != nil || n < 1 || n > f.max {
				return 0, fmt.Errorf("%s：步长 %q 无效", f.name, item[i+1:])
			}
			rng, step = item[:i], n
		}
		lo, hi := f.min, f.max
		switch {
		case rng == "*":
		case strings.Contains(rng, "-"):
			a, b, _ := strings.Cut(rng, "-")
			var err1, err2 error
			lo, err1 = strconv.Atoi(a)
			hi, err2 = strconv.Atoi(b)
			if err1 != nil || err2 != nil || lo > hi {
				return 0, fmt.Errorf("%s：范围 %q 无效", f.name, rng)
			}
		default:
			n, err := strconv.Atoi(rng)
			if err != nil {
				return 0, fmt.Errorf("%s：%q 不是数字", f.name, rng)
			}
			lo, hi = n, n
			if step > 1 {
				hi = f.max
			}
		}
		if lo < f.min || hi > f.max {
			return 0, fmt.Errorf("%s：取值应在 %d～%d", f.name, f.min, f.max)
		}
		for v := lo; v <= hi; v += step {
			bits |= 1 << v
		}
	}
	return bits, nil
}

// dayMatches 判断这一天（按 t 所在时区的日期）是否匹配日、月、周三段。
func (c Cron) dayMatches(t time.Time) bool {
	if c.month&(1<<int(t.Month())) == 0 {
		return false
	}
	dom := c.dom&(1<<t.Day()) != 0
	dow := c.dow&(1<<int(t.Weekday())) != 0
	if c.domStar || c.dowStar {
		return dom && dow
	}
	return dom || dow
}

// Matches 判断 t 所在的这一分钟（按 t 所在时区的墙钟时间）是否匹配。
func (c Cron) Matches(t time.Time) bool {
	return c.dayMatches(t) && c.hour&(1<<t.Hour()) != 0 && c.minute&(1<<t.Minute()) != 0
}

// cronSearchDays 是往后找运行时间时最多看多少天：不可能匹配的表达式（如 2 月 30 日）找到这里为止。
const cronSearchDays = 366 * 4

// CronNext 返回 from 之后（不含 from 所在的这一分钟）按 loc 的墙钟时间匹配任一表达式的前 n 个时刻。夏令时回拨时
// 重复的墙钟时间只算第一次（同定时开窗只运行一次），跳过的墙钟时间不运行。
func CronNext(crons []Cron, from time.Time, loc *time.Location, n int) []time.Time {
	var out []time.Time
	if len(crons) == 0 || n <= 0 {
		return out
	}
	t := from.In(loc).Truncate(time.Minute).Add(time.Minute)
	end := t.AddDate(0, 0, cronSearchDays)
	last := ""
	for t.Before(end) && len(out) < n {
		day := false
		for _, c := range crons {
			if c.dayMatches(t) {
				day = true
				break
			}
		}
		if !day {
			y, m, d := t.Date()
			t = time.Date(y, m, d+1, 0, 0, 0, 0, loc)
			continue
		}
		for _, c := range crons {
			if c.Matches(t) {
				if wall := t.Format("2006-01-02 15:04"); wall != last {
					out = append(out, t)
					last = wall
				}
				break
			}
		}
		t = t.Add(time.Minute)
	}
	return out
}

// ParseCrons 解析一组表达式，出错时说明是第几条。
func ParseCrons(exprs []string) ([]Cron, error) {
	out := make([]Cron, 0, len(exprs))
	for i, e := range exprs {
		c, err := ParseCron(e)
		if err != nil {
			if len(exprs) == 1 {
				return nil, err
			}
			return nil, fmt.Errorf("第 %d 条：%w", i+1, err)
		}
		out = append(out, c)
	}
	return out, nil
}
