package kiro

import (
	"net/http"
	"testing"
	"time"
)

func TestClassifyError(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   ErrorKind
	}{
		{429, `{"message":"You have reached the limit.","reason":"MONTHLY_REQUEST_COUNT"}`, KindQuotaExhausted},
		{402, `{"error":{"reason":"OVERAGE_REQUEST_LIMIT_EXCEEDED"}}`, KindQuotaExhausted},
		{429, `{"message":"slow","reason":"USER_REQUEST_RATE_EXCEEDED"}`, KindRateLimit},
		{429, `{"message":"We detected suspicious activity and applied temporary limits."}`, KindRateLimit},
		{429, `{"message":"5-minute credit limit exceeded"}`, KindRateLimit},
		{429, `{"message":"Too many requests, please wait before trying again."}`, KindRateLimit},
		{429, `{"message":"busy","reason":"INSUFFICIENT_MODEL_CAPACITY"}`, KindModelCapacity},
		{403, `{"message":"The bearer token included in the request is invalid."}`, KindUnauthorized},
		{401, `{}`, KindUnauthorized},
		{403, `{"message":"Your account is suspended. We have locked your account."}`, KindTOSViolation},
		{400, `{"reason":"TEMPORARILY_SUSPENDED"}`, KindTOSViolation},
		{403, `{"message":"This version of Kiro is no longer supported","reason":"FEATURE_NOT_SUPPORTED"}`, KindVersionUnsupported},
		{403, `{"message":"User is not authorized to make this call."}`, KindForbidden},
		{500, `{"reason":"TOOL_USE_RESULT_MISMATCH"}`, KindClientError},
		{503, `{"message":"Expected toolResult blocks at messages.3"}`, KindClientError},
		{400, `{"message":"Improperly formed request."}`, KindClientError},
		{500, `{"message":"internal"}`, KindServerError},
		{408, ``, KindServerError},
		{524, `error code: 524`, KindServerError},
	}
	for _, c := range cases {
		got := ClassifyError(c.status, http.Header{}, []byte(c.body), time.Now())
		if got.Kind != c.want {
			t.Errorf("%d %s → %s；想要 %s", c.status, c.body, got.Kind, c.want)
		}
	}
}

// 错误类型取 __type 或响应头，去掉命名空间；Retry-After 换算成恢复时间；说明截断。
func TestClassifyErrorFields(t *testing.T) {
	now := time.Now()
	h := http.Header{}
	h.Set("Retry-After", "30")
	e := ClassifyError(429, h, []byte(`{"__type":"com.amazon.aws.codewhisperer#ThrottlingException","message":"m","reason":"R"}`), now)
	if e.Type != "ThrottlingException" || e.Reason != "R" || e.Message != "m" || !e.ResetAt.Equal(now.Add(30*time.Second)) || e.Kind != KindModelCapacity {
		t.Fatalf("%+v", e)
	}
	h = http.Header{}
	h.Set("X-Amzn-Errortype", "AccessDeniedException:http://internal.amazon.com/coral/")
	if e := ClassifyError(403, h, []byte(`{}`), now); e.Type != "AccessDeniedException" || e.Kind != KindForbidden {
		t.Fatalf("%+v", e)
	}
	long := make([]byte, 20000)
	for i := range long {
		long[i] = 'a'
	}
	if e := ClassifyError(500, h, long, now); len(e.Raw) != rawLimit || len([]rune(e.Message)) != messageLimit+1 {
		t.Fatalf("截断：raw %d message %d", len(e.Raw), len(e.Message))
	}
}

func TestMaskKey(t *testing.T) {
	if got := MaskKey("ksk_abcdefghijklmnop"); got != "ksk_abcd…mnop" {
		t.Fatal(got)
	}
	if got := MaskKey("short"); got != "*****" {
		t.Fatal(got)
	}
}

// 上游包在模型错误外面的前缀去掉，原文留在 Raw；没有前缀的说明不变，只有前缀时保留原文。
func TestClassifyErrorCleansMessage(t *testing.T) {
	cases := map[string]string{
		`{"message":"Bedrock error message: The model returned the following errors: Could not process image","reason":"IMAGE_FORMAT_UNSUPPORTED"}`: "Could not process image",
		`{"message":"Bedrock error message: Input is too long"}`:                                                                                    "Input is too long",
		`{"message":"Improperly formed request."}`:                                                                                                  "Improperly formed request.",
		`{"message":"Bedrock error message: "}`:                                                                                                     "Bedrock error message:",
		`{"message":"See Bedrock error message: The model returned"}`:                                                                               "See Bedrock error message: The model returned",
	}
	for body, want := range cases {
		e := ClassifyError(400, http.Header{}, []byte(body), time.Now())
		if e.Message != want || e.Raw != body || e.Kind != KindClientError {
			t.Errorf("%s → %q (raw %q, kind %s)；想要 %q", body, e.Message, e.Raw, e.Kind, want)
		}
	}
}
