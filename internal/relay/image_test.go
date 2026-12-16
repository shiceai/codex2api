package relay

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/mockupstream"
	"github.com/shiceai/codex2api/internal/store"
	"github.com/shiceai/codex2api/internal/upstream"
)

const imageModel = "mock-image"

// imageReq 是一次生图请求，session 不为空时带会话标识（X-Session-Id）。
func imageReq(session string) Request {
	return Request{Op: upstream.OpImageGeneration, Body: []byte(`{"prompt":"a cat","model":"mock-image"}`), Model: imageModel,
		Protocol: store.ProtocolOpenAIImages, Session: session, SessionSource: store.SessionHeader}
}

// setPlan 给账号写入套餐名并重新加载号池。
func (e *env) setPlan(key, plan string) {
	e.t.Helper()
	if err := e.store.UpdateAccountSnapshot(context.Background(), e.ids[key], store.AccountSnapshot{Plan: plan}, false); err != nil {
		e.t.Fatal(err)
	}
	if err := e.relay.Reload(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

// 生图不看模型目录（图片模型不在目录里），只派给能生图的套餐；响应原样交回，用量记上图片输入。
func TestImageGeneration(t *testing.T) {
	e := newEnv(t, "free", "paid")
	e.setCatalog("free", standard)
	e.setCatalog("paid", standard)
	e.setPlan("free", "Mock Free")
	for range 3 {
		status, body, key, err := e.generateReq(context.Background(), imageReq(""))
		if err != nil || status != http.StatusOK || key != "paid" {
			t.Fatalf("应由 paid 返回 200：%s %d %v", key, status, err)
		}
		if !strings.Contains(body, mockupstream.ImagePNG) {
			t.Fatalf("响应体应是上游的 Images 响应：%s", body)
		}
	}
	if e.gen("free") != 0 {
		t.Fatalf("不能生图的账号不应收到请求：%d", e.gen("free"))
	}
	if got := e.up.LastBody("paid")["model"]; got != imageModel {
		t.Fatalf("上游收到的模型：%v", got)
	}

	ctx := withRequestID("img")
	req := imageReq("")
	req.Body = []byte(`{"prompt":"一只猫","model":"mock-image","size":"auto","quality":"auto","n":1,"output_format":"png"}`)
	resp, err := e.relay.Generate(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Close()
	rec, d := e.usageByRequest("img")
	if rec.Protocol != store.ProtocolOpenAIImages || rec.StatusCode != http.StatusOK || rec.PromptTokens != 50 ||
		rec.ImageTokens != 40 || rec.OutputTokens != 1056 || rec.TotalTokens != 1106 || rec.Stream {
		t.Fatalf("用量：%+v", rec)
	}
	if len(d.Attempts) != 1 || d.Attempts[0].Result != "success" {
		t.Fatalf("尝试列表：%+v", d.Attempts)
	}
	png, _ := base64.StdEncoding.DecodeString(mockupstream.ImagePNG)
	want := store.UsageImage{Op: store.ImageOpGeneration, PromptChars: 3, Size: "auto", Quality: "auto", Format: "png", N: 1,
		Returned: 1, Bytes: int64(len(png)), ServedSize: "1024x1536", ServedQuality: "medium", ServedBackground: "opaque"}
	if d.Image == nil || *d.Image != want {
		t.Fatalf("图片的参数和结果：%+v", d.Image)
	}
}

// 号池里没有能生图的账号：返回 403，不为找模型去刷新模型目录。
func TestImageNoAccount(t *testing.T) {
	e := newEnv(t, "free")
	e.setPlan("free", "Mock Free")
	_, _, _, err := e.generateReq(context.Background(), imageReq(""))
	if re := relayError(t, err); re.Status != http.StatusForbidden || re.Code != "PERMISSION_DENIED" {
		t.Fatalf("应返回 403：%+v", re)
	}
	if gen, control := e.up.Calls("free"); gen != 0 || control != 0 {
		t.Fatalf("不应请求上游：生成 %d 控制面 %d", gen, control)
	}
	// 没发到上游的失败也记下请求的参数。
	ctx := withRequestID("img-none")
	_, _ = e.relay.Generate(ctx, imageReq(""))
	if _, d := e.usageByRequest("img-none"); d.Image == nil || d.Image.Op != store.ImageOpGeneration || d.Image.PromptChars != 5 || d.Image.Returned != 0 {
		t.Fatalf("没号可用时的图片参数：%+v", d.Image)
	}
}

// 上游失败和读响应中途断开都换号，客户端无感。
func TestImageFailover(t *testing.T) {
	for _, code := range []int{mockupstream.RateLimited, mockupstream.DropMidStream} {
		e := newEnv(t, "a", "b")
		p := e.relay.Policy()
		p.RateLimitRetryDelay = 0
		e.relay.SetPolicy(p)
		e.up.Script("a", code)
		status, body, key, err := e.generateReq(context.Background(), imageReq(""))
		if err != nil || status != http.StatusOK || key != "b" || !strings.Contains(body, mockupstream.ImagePNG) {
			t.Fatalf("%d：应换到 b 返回 200：%s %d %v %s", code, key, status, err, body)
		}
		if e.gen("a") != 1 || e.gen("b") != 1 {
			t.Fatalf("%d：a、b 各应调用 1 次：%d %d", code, e.gen("a"), e.gen("b"))
		}
	}
}

// 生图额度用完（429 usage_limit_reached）只冷却这个号的生图模型：生图的限额和账号的额度窗口是两回事，对话的模型照常可用，
// 上游没给恢复时间时按默认时长冷却，不等额度窗口重置。
func TestImageQuotaCooldown(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.setPlan("b", "Mock Free")
	e.setQuota("a", upstream.QuotaWindow{Name: "每周", Remaining: 0.5, Reset: time.Now().Add(72 * time.Hour)})
	e.up.Script("a", mockupstream.QuotaExhausted)
	_, _, _, err := e.generateReq(context.Background(), imageReq(""))
	if re := relayError(t, err); re.Status != http.StatusTooManyRequests {
		t.Fatalf("唯一能生图的号额度用完应返回 429：%+v", re)
	}
	cds := e.relay.Cooldowns()[e.ids["a"]]
	if len(cds) != 1 || cds[0].Model != imageModel {
		t.Fatalf("只应冷却生图模型：%+v", cds)
	}
	if left := time.Until(cds[0].Until); left > quotaCooldown || left < quotaCooldown-time.Minute {
		t.Fatalf("冷却时长应是默认的 %v，实际 %v", quotaCooldown, left)
	}
	if _, _, key, err := e.generate(standard, false); err != nil {
		t.Fatalf("对话应照常可用：%s %v", key, err)
	}
}

// 生图跟着对话用的账号（图片模型和对话的模型不同，按会话标识认）；对话的账号不能生图时临时借号，不改对话的绑定。
func TestImageFollowsConversation(t *testing.T) {
	e := stickyEnv(t, "a", "b", "c")
	_, _, first, err := e.generateTurn("conv")
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, _, key, err := e.generateReq(context.Background(), imageReq("conv")); err != nil || key != first {
			t.Fatalf("生图应用对话的账号 %s，实际 %s %v", first, key, err)
		}
	}

	e.setPlan(first, "Mock Free")
	ctx := withRequestID("img-borrow")
	resp, err := e.relay.Generate(ctx, imageReq("conv"))
	if err != nil {
		t.Fatal(err)
	}
	if got := e.account(resp.call.lease.Account.ID); got == first {
		t.Fatal("不能生图的账号不应接生图请求")
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Close()
	if _, _, key, err := e.generateTurn("conv"); err != nil || key != first {
		t.Fatalf("对话应仍在 %s，实际 %s %v", first, key, err)
	}
	_, d := e.usageByRequest("img-borrow")
	if d.Affinity == nil || d.Affinity.Result != AffinityDiverted {
		t.Fatalf("生图换了账号应记临时借号：%+v", d.Affinity)
	}
}

// 图片的参数：改图数输入的图片和遮罩；参数只收字符串、截短，张数只收正数；不是 JSON 时只有种类；响应按 b64_json 算图片大小。
func TestImageDetail(t *testing.T) {
	long := strings.Repeat("x", 40)
	body := `{"prompt":"把苹果变绿","images":[{"image_url":"data:image/png;base64,AAAA"},{"image_url":"https://x"}],` +
		`"mask":{"image_url":"data:image/png;base64,AAAA"},"size":" ` + long + ` ","quality":3,"n":-2,"frame_count":9,"output_format":"gif"}`
	im := imageRequest(upstream.OpImageEdit, []byte(body))
	want := store.UsageImage{Op: store.ImageOpEdit, PromptChars: 5, Size: long[:imageParamMax], Format: "gif", Frames: 9, Inputs: 2, Mask: true}
	if *im != want {
		t.Fatalf("改图参数：%+v", im)
	}
	if im := imageRequest(upstream.OpImageGeneration, []byte("not json")); *im != (store.UsageImage{Op: store.ImageOpGeneration}) {
		t.Fatalf("不是 JSON：%+v", im)
	}
	if imageRequest(upstream.OpResponses, []byte(body)) != nil {
		t.Fatal("对话请求不应有图片参数")
	}
	// 解码后 1、2、3 字节（两个、一个、没有填充）加一张没有 b64_json 的。
	resp := `{"data":[{"b64_json":"QQ=="},{"b64_json":"QUI="},{"b64_json":"QUJD"},{"url":"https://x"}],"output_format":"webp"}`
	im = &store.UsageImage{}
	imageResult(im, []byte(resp))
	if im.Returned != 4 || im.Bytes != 6 || im.ServedFormat != "webp" || im.ServedSize != "" {
		t.Fatalf("响应：%+v", im)
	}
	imageResult(nil, []byte(resp)) // 不是生图请求时不记
}

// 生图、改图失败时的请求摘要：prompt 记作一条用户消息，images 和 mask 计进图片。
func TestImageRequestSummary(t *testing.T) {
	body := `{"prompt":"把苹果变绿","images":[{"image_url":"data:image/png;base64,AAAA"},{"image_url":"data:image/png;base64,AAAAAAAA"}],` +
		`"mask":{"image_url":"data:image/png;base64,AAAA"},"model":"gpt-image-2"}`
	s := summarizeRequest([]byte(body), len(body))
	if s.Turns != 1 || s.Roles["user"] != 1 || s.TextChars != 5 || len(s.Media) != 1 || s.Media[0].MimeType != "image/png" ||
		s.Media[0].Count != 3 || s.Media[0].Bytes != 12 {
		t.Fatalf("summary = %+v", s)
	}
}
