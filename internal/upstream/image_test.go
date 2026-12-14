package upstream

import "testing"

func TestImageUsage(t *testing.T) {
	body := []byte(`{"created":1,"data":[{"b64_json":"aGVsbG8="}],"usage":{"input_tokens":120,` +
		`"input_tokens_details":{"text_tokens":20,"image_tokens":100,"cached_tokens":8},"output_tokens":1056,` +
		`"output_tokens_details":{"image_tokens":1056,"text_tokens":0},"total_tokens":1176}}`)
	u := ImageUsage(body)
	if u == nil {
		t.Fatal("usage = nil")
	}
	if u.InputTokens != 120 || u.ImageTokens != 100 || u.CachedTokens != 8 || u.OutputTokens != 1056 || u.ReasoningTokens != 0 {
		t.Fatalf("usage = %+v", *u)
	}
	if u := ImageUsage([]byte(`{"data":[]}`)); u != nil {
		t.Fatalf("no usage: got %+v", *u)
	}
	// 只报总数时图片部分记 0；图片部分超过总数时按总数截。
	if u := ImageUsage([]byte(`{"usage":{"input_tokens":10,"input_tokens_details":{"image_tokens":50},"output_tokens":3}}`)); u == nil || u.ImageTokens != 10 {
		t.Fatalf("clamp: %+v", u)
	}
}
