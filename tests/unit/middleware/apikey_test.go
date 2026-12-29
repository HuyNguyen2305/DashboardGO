package middleware_test

import (
	"bytes"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"dashboardgo/internal/middleware"
)

func TestRequireKey(t *testing.T) {
	keys := map[[sha256.Size]byte]string{sha256.Sum256([]byte("good-key")): "website"}
	cases := []struct {
		name, auth string
		keys       map[[sha256.Size]byte]string
		want       int
	}{
		{"right key", "Bearer good-key", keys, http.StatusOK},
		{"scheme in any case", "bearer good-key", keys, http.StatusOK},
		{"no header", "", keys, http.StatusUnauthorized},
		{"wrong key", "Bearer bad-key", keys, http.StatusUnauthorized},
		{"no scheme", "good-key", keys, http.StatusUnauthorized},
		{"other scheme", "Basic good-key", keys, http.StatusUnauthorized},
		{"no keys configured", "Bearer good-key", nil, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			reached := false
			r := gin.New()
			r.Use(middleware.RequestID(), middleware.Logger(slog.New(slog.NewTextHandler(&logs, nil))), middleware.RequireKey(tc.keys))
			r.GET("/", func(*gin.Context) { reached = true })
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
			req.Header.Set("Authorization", tc.auth)

			w := serve(r, req)

			assert.Equal(t, tc.want, w.Code)
			assert.Equal(t, tc.want == http.StatusOK, reached)
			if tc.want == http.StatusOK {
				assert.Contains(t, logs.String(), "client=website")
			} else {
				assert.Contains(t, w.Body.String(), `"error":"a valid API key is required","request_id":"`)
				assert.Equal(t, "Bearer", w.Header().Get("WWW-Authenticate"))
				assert.NotContains(t, logs.String(), "client=")
			}
			assert.NotContains(t, logs.String(), "-key")
		})
	}
}
