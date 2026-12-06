package relay

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shiceai/codex2api/internal/pool"
	"github.com/shiceai/codex2api/internal/upstream"
)

// 给客户端的错误信息不透露号池的内部情况（账号、号池、封禁），这些只进日志和用量（见 Error）。
func TestClientMessagesHideAccounts(t *testing.T) {
	r := &Relay{}
	r.pause.Store(&PoolPause{Since: time.Now(), Until: time.Now().Add(time.Hour), AccountID: 1})
	cause := errors.New("cause")
	cases := map[string]*Error{
		"pool paused":     r.pausedError(),
		"rate limited":    errRateLimited(time.Second, cause),
		"busy":            exhaustedError(&pool.UnavailableError{Busy: true}, nil, 0),
		"model not found": errModelNotFound("m"),
		"unavailable":     errUnavailable(cause),
		"mid-stream 429":  errMidStream(upstream.Failure{Status: http.StatusTooManyRequests, Kind: upstream.KindRateLimit}),
		"upstream 403":    errFromUpstream(upstream.Failure{Status: http.StatusForbidden, Message: "account suspended"}),
	}
	for name, e := range cases {
		msg := strings.ToLower(e.Message)
		for _, word := range []string{"account", "pool", "suspend", "terms of service"} {
			if strings.Contains(msg, word) {
				t.Errorf("%s: client message %q mentions %q", name, e.Message, word)
			}
		}
	}
}
