package relay

import (
	"testing"
	"time"
)

// 按版本标记刷新目录：生成响应报的标记和账号记的不同时，后台刷新这个账号的目录（连同标记），号池换上新目录；同样的
// 标记不再刷新；上游的目录变了、响应报了新标记时再刷新；同一个账号来得太勤的等到间隔后再刷。
func TestRefreshOnModelsTag(t *testing.T) {
	defer func(gap time.Duration) { catalogTagGap = gap }(catalogTagGap)
	catalogTagGap = 0
	e := newEnv(t, "a")
	e.up.ReportModelsTag()
	e.up.SetCatalog("a", "m1")
	id := e.ids["a"]

	waitCatalog := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			got := ""
			for _, m := range e.relay.pool.Accounts()[0].Catalog() {
				got += m.ID + ","
			}
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("目录 = %q，期望 %q", got, want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	controls := func() int {
		_, n := e.up.Calls("a")
		return n
	}

	// 账号还没有标记（没取过目录）：第一个响应就触发刷新。
	if status, _, _, err := e.generate("m1", false); err != nil || status != 200 {
		t.Fatalf("generate: %d %v", status, err)
	}
	waitCatalog("m1,")
	a, err := e.store.GetAccount(t.Context(), e.enc, id)
	if err != nil || a.ModelsTag == "" || controls() != 1 {
		t.Fatalf("应刷新一次目录并记下标记：tag=%q controls=%d %v", a.ModelsTag, controls(), err)
	}

	// 标记没变：不刷新。
	e.generate("m1", false)
	time.Sleep(50 * time.Millisecond)
	if n := controls(); n != 1 {
		t.Fatalf("标记没变不应刷新，实际取了 %d 次目录", n)
	}

	// 上游的目录变了：下一个响应报新标记，刷新后号池里有新模型。
	e.up.SetCatalog("a", "m1", "m2")
	e.generate("m1", false)
	waitCatalog("m1,m2,")

	// 间隔没到：先不刷，到时间再刷。
	catalogTagGap = 300 * time.Millisecond
	e.up.SetCatalog("a", "m1", "m2", "m3")
	start := time.Now()
	e.generate("m1", false)
	waitCatalog("m1,m2,m3,")
	if time.Since(start) < 100*time.Millisecond {
		t.Fatal("间隔没到不应马上刷新")
	}
}
