package upstream

import "testing"

// 输入种类随目录存取，Accepts 按它判断；没给时当作不知道。
func TestModelInputs(t *testing.T) {
	raw := MarshalModels([]Model{{ID: "a", Inputs: []string{"text", "image", "audio"}}, {ID: "b"}})
	got := UnmarshalModels(raw)
	if len(got) != 2 || !got[0].Accepts("audio") || !got[0].Accepts("image") || got[0].Accepts("video") {
		t.Fatalf("models = %+v (raw %s)", got, raw)
	}
	if got[1].Inputs != nil || got[1].Accepts("text") {
		t.Fatalf("model without inputs = %+v", got[1])
	}
}
