package mergeservice

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOnlyASignedNotificationRings(t *testing.T) {
	const body = `{"action":"reviewed","repository":{"full_name":"alpha/apps"}}`
	sign := func(secret, text string) string {
		sum := hmac.New(sha256.New, []byte(secret))
		sum.Write([]byte(text))
		return hex.EncodeToString(sum.Sum(nil))
	}
	for _, c := range []struct {
		what, body, signature string
		status                int
		rings                 bool
	}{
		{"signed", body, sign("right", body), 204, true},
		{"signed with another secret", body, sign("wrong", body), 401, false},
		{"without a signature", body, "", 401, false},
		{"with a signature that is no hex", body, "xyz", 401, false},
		{"with the signature of another body", body + " ", sign("right", body), 401, false},
		{"about no repository", `{}`, sign("right", `{}`), 400, false},
		{"that is no JSON", `x`, sign("right", `x`), 400, false},
	} {
		s := New(Config{})
		request := httptest.NewRequest("POST", "/notifications", strings.NewReader(c.body))
		request.Header.Set("X-Forgejo-Signature", c.signature)
		answer := httptest.NewRecorder()
		s.Notifications("right").ServeHTTP(answer, request)
		if answer.Code != c.status || len(s.bell) == 1 != c.rings {
			t.Errorf("a notification %s: %d, and %d rings", c.what, answer.Code, len(s.bell))
		}
	}
	// More of them than anybody can use must not block the forge.
	s := New(Config{})
	for range 100 {
		request := httptest.NewRequest("POST", "/notifications", strings.NewReader(body))
		request.Header.Set("X-Forgejo-Signature", sign("right", body))
		s.Notifications("right").ServeHTTP(httptest.NewRecorder(), request)
	}
}
