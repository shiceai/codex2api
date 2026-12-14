package main

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"time"
)

// runAuth 写一份假的 auth.json（不是真凭据，签名是假的）：CLI 不校验签名，按令牌里的声明认账号和过期时间。-expired 时
// 访问令牌已过期、上次刷新很早，CLI 会先刷新令牌。
func runAuth(args []string) error {
	fs := flag.NewFlagSet("auth", flag.ExitOnError)
	expired := fs.Bool("expired", false, "令牌已过期")
	_ = fs.Parse(args)
	now := time.Now().Unix()
	exp, last := now+10*24*3600, time.Now().UTC().Format(time.RFC3339)
	if *expired {
		exp, last = now-3600, "2026-01-01T00:00:00Z"
	}
	const acct = "00000000-0000-4000-8000-000000000001"
	claims := map[string]any{"chatgpt_account_id": acct, "chatgpt_plan_type": "plus", "chatgpt_user_id": "user-capture", "user_id": "user-capture"}
	jwt := func(payload map[string]any) string {
		enc := func(v any) string {
			b, _ := json.Marshal(v)
			return base64.RawURLEncoding.EncodeToString(b)
		}
		return enc(map[string]any{"alg": "RS256", "typ": "JWT"}) + "." + enc(payload) + ".c2ln"
	}
	auth := map[string]any{
		"OPENAI_API_KEY": nil,
		"tokens": map[string]any{
			"id_token": jwt(map[string]any{"email": "capture@example.com", "https://api.openai.com/auth": claims, "exp": exp,
				"iat": now - 7200, "iss": "https://auth.openai.com"}),
			"access_token":  jwt(map[string]any{"https://api.openai.com/auth": claims, "exp": exp, "iat": now - 7200}),
			"refresh_token": "rt_fake_clientcheck_0123456789",
			"account_id":    acct,
		},
		"last_refresh": last,
	}
	b, err := json.MarshalIndent(auth, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

func pemEncode(typ string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}

func pemBlock(b []byte) []byte {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil
	}
	return blk.Bytes
}
