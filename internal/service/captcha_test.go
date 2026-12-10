package service

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"easyimage/config"
)

func TestBuiltinCaptchaHidesAnswerAndVerifies(t *testing.T) {
	cfg := &config.Config{
		Captcha:     1,
		CaptchaType: CaptchaTypeBuiltin,
		Password:    "test-password-hash",
	}

	data := GenerateCaptcha(cfg)
	if data.Type != "builtin" {
		t.Fatalf("Type = %q, want builtin", data.Type)
	}
	if data.Token == "" || data.Question == "" {
		t.Fatalf("missing token or question: %+v", data)
	}

	var a, b int
	if _, err := fmt.Sscanf(data.Question, "%d + %d = ?", &a, &b); err != nil {
		t.Fatalf("unexpected question format %q: %v", data.Question, err)
	}
	expectedAnswer := fmt.Sprintf("%d", a+b)

	// Decode the client-visible token payload and verify it does not expose the answer.
	parts := strings.SplitN(data.Token, ".", 2)
	if len(parts) != 2 {
		t.Fatalf("unexpected token format: %q", data.Token)
	}
	rawPayload, err := base64.URLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode token payload: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawPayload, &decoded); err != nil {
		t.Fatalf("unmarshal token payload: %v", err)
	}
	if _, leaked := decoded["a"]; leaked {
		t.Fatalf("captcha token payload leaked answer field: %s", rawPayload)
	}
	if _, ok := decoded["n"]; !ok {
		t.Fatalf("captcha token payload missing nonce: %s", rawPayload)
	}

	if ok, msg := VerifyCaptcha(cfg, " "+expectedAnswer+" ", data.Token, "", "", ""); !ok {
		t.Fatalf("VerifyCaptcha rejected correct answer %q: %s", expectedAnswer, msg)
	}
	if ok, _ := VerifyCaptcha(cfg, fmt.Sprintf("%d", a+b+1), data.Token, "", "", ""); ok {
		t.Fatal("VerifyCaptcha accepted wrong answer")
	}

	// Tampering with ExpiresAt in the payload must invalidate the MAC.
	tamperedPayload, _ := json.Marshal(captchaTokenData{
		Nonce:     decoded["n"].(string),
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	tamperedToken := base64.URLEncoding.EncodeToString(tamperedPayload) + "." + parts[1]
	if ok, _ := VerifyCaptcha(cfg, expectedAnswer, tamperedToken, "", "", ""); ok {
		t.Fatal("VerifyCaptcha accepted tampered token payload")
	}

	// Expired tokens must be rejected even with a valid MAC.
	expiredPayload, _ := json.Marshal(captchaTokenData{
		Nonce:     "expired-nonce",
		ExpiresAt: time.Now().Add(-time.Minute).Unix(),
	})
	expiredEncoded := base64.URLEncoding.EncodeToString(expiredPayload)
	expiredSig := captchaTokenMAC(generateCaptchaHMACKey(cfg), expiredEncoded, expectedAnswer)
	expiredToken := expiredEncoded + "." + base64.URLEncoding.EncodeToString(expiredSig)
	if ok, msg := VerifyCaptcha(cfg, expectedAnswer, expiredToken, "", "", ""); ok || !strings.Contains(msg, "过期") {
		t.Fatalf("VerifyCaptcha expired token = (%v, %q), want expired rejection", ok, msg)
	}
}
