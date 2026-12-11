package relay

import (
	"testing"
	"time"
)

func TestParseCron(t *testing.T) {
	for _, ok := range []string{"0 8 * * *", "*/15 * * * *", "0 9-18/3 * * 1-5", "30 7,19 1,15 * 0", "0 0 * * 7", "5/20 * * * *"} {
		if _, err := ParseCron(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "0 8 * *", "0 8 * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *",
		"* * * * 8", "5-1 * * * *", "*/0 * * * *", "a * * * *", "@daily", "0 8 * * MON"} {
		if _, err := ParseCron(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func TestCronMatches(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse("2006-01-02 15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cases := []struct {
		expr, at string
		want     bool
	}{
		{"30 8 * * 1-5", "2026-12-11 08:30", true}, // 周五
		{"30 8 * * 1-5", "2026-12-12 08:30", false},
		{"30 8 * * 1-5", "2026-12-11 08:31", false},
		{"0 */6 * * *", "2026-12-11 18:00", true},
		{"0 */6 * * *", "2026-12-11 19:00", false},
		{"0 0 * * 7", "2026-12-13 00:00", true}, // 周日写 7
		{"0 0 * * 0", "2026-12-13 00:00", true},
		// 日和周都限定时满足其一即可。
		{"0 0 1 * 1", "2026-12-01 00:00", true}, // 周二、1 号
		{"0 0 1 * 1", "2026-12-07 00:00", true}, // 周一
		{"0 0 1 * 1", "2026-12-08 00:00", false},
		// 只限定一个时按它。
		{"0 0 1 * *", "2026-12-07 00:00", false},
		{"0 0 */2 * *", "2026-12-03 00:00", true},
		{"5/20 * * * *", "2026-12-11 10:45", true},
		{"5/20 * * * *", "2026-12-11 10:00", false},
	}
	for _, c := range cases {
		cr, err := ParseCron(c.expr)
		if err != nil {
			t.Fatal(err)
		}
		if got := cr.Matches(at(c.at)); got != c.want {
			t.Errorf("%q at %s: got %v", c.expr, c.at, got)
		}
	}
}

func TestCronNext(t *testing.T) {
	parse := func(exprs ...string) []Cron {
		cs, err := ParseCrons(exprs)
		if err != nil {
			t.Fatal(err)
		}
		return cs
	}
	sh, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 12, 11, 8, 0, 30, 0, sh)
	got := CronNext(parse("0 8 * * *", "30 12 * * 1-5"), from, sh, 3)
	want := []string{"2026-12-11 12:30", "2026-12-12 08:00", "2026-12-13 08:00"}
	if len(got) != 3 {
		t.Fatalf("got %v", got)
	}
	for i, g := range got {
		if s := g.In(sh).Format(cronWallFmt); s != want[i] {
			t.Errorf("#%d: got %s want %s", i, s, want[i])
		}
	}
	// 不可能的日期找不到。
	if got := CronNext(parse("0 0 30 2 *"), from, sh, 3); len(got) != 0 {
		t.Fatalf("2 月 30 日: %v", got)
	}

	// 夏令时：回拨时重复的 1:30 只算一次，拨快时跳过的 2:30 不运行。
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	got = CronNext(parse("30 1 * * *"), time.Date(2026, 10, 31, 12, 0, 0, 0, ny), ny, 3)
	if len(got) != 3 || got[0].Format(time.RFC3339) != "2026-11-01T01:30:00-04:00" || got[1].In(ny).Day() != 2 {
		t.Fatalf("fall back: %v", got)
	}
	got = CronNext(parse("30 2 * * *"), time.Date(2026, 3, 7, 12, 0, 0, 0, ny), ny, 2)
	if len(got) != 2 || got[0].In(ny).Day() != 9 || got[1].In(ny).Day() != 10 {
		t.Fatalf("spring forward: %v", got)
	}
}
