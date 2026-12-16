package convert

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// replayStore 是测试用的回复记录：按 ReplayEntry 的键存，Replay 时查。
type replayStore map[Digest][]json.RawMessage

func (s replayStore) remember(t *testing.T, end Digest, output ...string) {
	t.Helper()
	raws := make([]json.RawMessage, 0, len(output))
	for _, o := range output {
		raws = append(raws, json.RawMessage(o))
	}
	key, items, ok := ReplayEntry(end, raws)
	if !ok {
		t.Fatal("回复有可见内容，应能记下")
	}
	s[key] = items
}

func (s replayStore) replay(body string) (string, Digest, int, bool) {
	out, end, n, ok := Replay([]byte(body), func(k Digest) []json.RawMessage { return s[k] })
	return string(out), end, n, ok
}

const (
	dev       = `{"content":[{"text":"be brief","type":"input_text"}],"role":"developer","type":"message"}`
	user1     = `{"content":[{"text":"hi","type":"input_text"}],"role":"user","type":"message"}`
	user2     = `{"content":[{"text":"weather?","type":"input_text"}],"role":"user","type":"message"}`
	user3     = `{"content":[{"text":"thanks","type":"input_text"}],"role":"user","type":"message"}`
	reasoning = `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"gAAAAA-1"}`
	upMsg     = `{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Hello there.","annotations":[]}]}`
	// 客户端带回的同一条回复（Chat 转出来的样子）：只有正文。
	clientMsg  = `{"content":[{"text":"Hello there.","type":"output_text"}],"role":"assistant","type":"message"}`
	reasoning2 = `{"id":"rs_2","type":"reasoning","summary":[],"encrypted_content":"gAAAAA-2"}`
	upCall     = `{"id":"fc_2","type":"function_call","status":"completed","call_id":"call_2","name":"weather","arguments":"{\"city\":\"Paris\",\"unit\":\"c\"}"}`
	// 客户端带回的调用：参数的键换了顺序、多了空白。
	clientCall = `{"arguments":"{ \"unit\": \"c\", \"city\": \"Paris\" }","call_id":"call_2","name":"weather","type":"function_call"}`
	callOutput = `{"call_id":"call_2","output":"sunny","type":"function_call_output"}`
)

func body(items ...string) string {
	return `{"input":[` + strings.Join(items, ",") + `],"model":"m","stream":true}`
}

// 多轮对话：每轮的回复记下来，下一轮客户端带回时换回上游的原始输出（推理、条目 ID），前面各轮先换、后面的轮次按换过的
// 前文认；空白、参数的键顺序不影响。
func TestReplayTurns(t *testing.T) {
	s := replayStore{}
	out, end1, n, ok := s.replay(body(dev, user1))
	if !ok || n != 0 || out != body(dev, user1) {
		t.Fatalf("第一轮没有可换的：%d %v %s", n, ok, out)
	}
	s.remember(t, end1, reasoning, upMsg)

	out, end2, n, _ := s.replay(body(dev, user1, clientMsg, user2))
	if want := body(dev, user1, reasoning, upMsg, user2); n != 1 || out != want {
		t.Fatalf("第二轮应换回第一轮的原始输出：%d\n got %s\nwant %s", n, out, want)
	}
	// 记第二轮：工具调用。客户端的正文首尾多了空白。
	s.remember(t, end2, reasoning2, upCall)
	padded := strings.Replace(clientMsg, `"Hello there."`, `"  Hello there.\n"`, 1)
	out, _, n, _ = s.replay(body(dev, user1, padded, user2, clientCall, callOutput, user3))
	if want := body(dev, user1, reasoning, upMsg, user2, reasoning2, upCall, callOutput, user3); n != 2 || out != want {
		t.Fatalf("第三轮应换回前两轮：%d\n got %s\nwant %s", n, out, want)
	}
}

// 前文或回复对不上时不换：改了前面的消息、改了回复的正文、换了工具参数。
func TestReplayMismatch(t *testing.T) {
	s := replayStore{}
	_, end1, _, _ := s.replay(body(dev, user1))
	s.remember(t, end1, reasoning, upMsg)

	edited := strings.Replace(user1, `"hi"`, `"hello"`, 1)
	if out, _, n, _ := s.replay(body(dev, edited, clientMsg, user2)); n != 0 || out != body(dev, edited, clientMsg, user2) {
		t.Fatalf("前文改了不应换：%d %s", n, out)
	}
	changed := strings.Replace(clientMsg, "Hello there.", "Hello!", 1)
	if _, _, n, _ := s.replay(body(dev, user1, changed, user2)); n != 0 {
		t.Fatal("回复改了不应换")
	}
	// 只少了开头的 developer 消息，前文也不同。
	if _, _, n, _ := s.replay(body(user1, clientMsg, user2)); n != 0 {
		t.Fatal("少了前文不应换")
	}

	_, end2, _, _ := s.replay(body(dev, user1, clientMsg, user2))
	s.remember(t, end2, upCall)
	other := strings.Replace(clientCall, "Paris", "Rome", 1)
	if out, _, n, _ := s.replay(body(dev, user1, clientMsg, user2, other, callOutput)); n != 1 || strings.Contains(out, "fc_2") {
		t.Fatalf("工具参数不同的那轮不应换（第一轮照换）：%d %s", n, out)
	}
}

// 没带加密内容的推理不记（无状态请求里上游认不了）；只有推理、没有可见内容的回复不记；input 不是数组时不处理。
func TestReplayEntry(t *testing.T) {
	bare := `{"id":"rs_0","type":"reasoning","summary":[{"type":"summary_text","text":"x"}]}`
	_, items, ok := ReplayEntry(Digest{}, []json.RawMessage{json.RawMessage(bare), json.RawMessage(upMsg)})
	if !ok || len(items) != 1 || string(items[0]) != upMsg {
		t.Fatalf("没带加密内容的推理应去掉：%v %s", ok, items)
	}
	if _, _, ok := ReplayEntry(Digest{}, []json.RawMessage{json.RawMessage(reasoning)}); ok {
		t.Fatal("没有可见内容的回复不应记")
	}
	if _, _, _, ok := Replay([]byte(`{"input":"hi"}`), nil); ok {
		t.Fatal("字符串 input 不处理")
	}
}

// 流式：response.completed 带输出时用它，不带时按 output_index 用逐条的 output_item.done；没完成时没有。
func TestOutputCollect(t *testing.T) {
	var o Output
	o.Event([]byte(`{"type":"response.output_item.done","output_index":1,"item":` + upMsg + `}`))
	o.Event([]byte(`{"type":"response.output_item.done","output_index":0,"item":` + reasoning + `}`))
	if _, ok := o.Items(); ok {
		t.Fatal("没读到 response.completed 不应完成")
	}
	o.Event([]byte(`{"type":"response.completed","response":{"status":"completed","output":[]}}`))
	items, ok := o.Items()
	if !ok || len(items) != 2 || string(items[0]) != reasoning || string(items[1]) != upMsg {
		t.Fatalf("应按 output_index 排：%v %s", ok, items)
	}

	var full Output
	full.Event([]byte(`{"type":"response.completed","response":{"status":"completed","output":[` + upMsg + `]}}`))
	if items, ok := full.Items(); !ok || len(items) != 1 || gjson.GetBytes(items[0], "id").String() != "msg_1" {
		t.Fatalf("应用 response.completed 的输出：%v %s", ok, items)
	}
	if _, ok := OutputOf(`{"status":"incomplete","output":[` + upMsg + `]}`); ok {
		t.Fatal("没完成的响应不记")
	}
}
