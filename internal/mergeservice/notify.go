package mergeservice

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
)

// Notifications answers the forge's webhook. A notification only makes the next look at a
// repository come earlier. It says nothing that this process believes, so a forged one
// could at most cost a look. The signature keeps others from asking for looks all the time.
func (s *Service) Notifications(secret string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		if err != nil {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		given, err := hex.DecodeString(r.Header.Get("X-Forgejo-Signature"))
		right := hmac.New(sha256.New, []byte(secret))
		right.Write(body)
		if err != nil || !hmac.Equal(given, right.Sum(nil)) {
			http.Error(w, "wrong signature", http.StatusUnauthorized)
			return
		}
		var about struct {
			Repository struct {
				Name string `json:"full_name"`
			} `json:"repository"`
		}
		if json.Unmarshal(body, &about) != nil || about.Repository.Name == "" {
			http.Error(w, "names no repository", http.StatusBadRequest)
			return
		}
		select {
		case s.bell <- about.Repository.Name:
		default: // the next look comes within seconds anyway
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
