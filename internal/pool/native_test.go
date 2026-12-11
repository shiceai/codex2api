package pool

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 原样对象：号池加载时按内容标识接回目录里的模型（库里没有的留空）；NativeModels 按账号 ID、目录顺序合并，同一个
// 模型取第一个有原样对象的账号的。
func TestNativeModels(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	add := func(email string, models ...upstream.Model) {
		t.Helper()
		if err := f.store.SaveModelNatives(ctx, upstream.ModelNatives(models)); err != nil {
			t.Fatal(err)
		}
		a := &store.Account{Email: email, Identity: email, Credential: email, Status: store.StatusEnabled,
			ModelsJSON: upstream.MarshalModels(models)}
		if err := f.store.CreateAccount(ctx, f.enc, a); err != nil {
			t.Fatal(err)
		}
	}
	native := func(s string) json.RawMessage { return json.RawMessage(`{"slug":"` + s + `"}`) }
	add("a1", upstream.Model{ID: "a", Native: native("a1")}, upstream.Model{ID: "b"})
	add("a2", upstream.Model{ID: "b", Native: native("b2")}, upstream.Model{ID: "c", Native: native("c2")},
		upstream.Model{ID: "a", Native: native("a2")})
	f.reload()

	check := func(want string) {
		t.Helper()
		got := ""
		for _, m := range f.pool.NativeModels(nil) {
			got += m.ID + "=" + string(m.Native) + " "
		}
		if got != want {
			t.Fatalf("NativeModels = %s，期望 %s", got, want)
		}
	}
	check(`a={"slug":"a1"} b={"slug":"b2"} c={"slug":"c2"} `)
	if m, ok := f.pool.snapshot()[0].Model("a"); !ok || string(m.Native) != `{"slug":"a1"}` {
		t.Fatalf("账号的模型也应接上原样对象：%+v", m)
	}

	// 库里没有的原样对象：模型照样在目录里，只是没有原样对象。
	lost := &store.Account{Email: "a3", Identity: "a3", Credential: "a3", Status: store.StatusEnabled,
		ModelsJSON: upstream.MarshalModels([]upstream.Model{{ID: "d", Native: native("d3")}})}
	if err := f.store.CreateAccount(ctx, f.enc, lost); err != nil {
		t.Fatal(err)
	}
	f.reload()
	check(`a={"slug":"a1"} b={"slug":"b2"} c={"slug":"c2"} `)
	if _, ok := f.pool.snapshot()[2].Model("d"); !ok {
		t.Fatal("没有原样对象的模型照样在目录里")
	}
}
