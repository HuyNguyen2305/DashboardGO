package middleware

import (
	"crypto/sha256"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"dashboardgo/internal/dto"
)

// clientContext is where RequireKey leaves the key's name for Logger.
const clientContext = "middleware.client"

// RequireKey lets a request through only with one of keys (the SHA-256 of each key to its name) in its
// "Authorization: Bearer" header. No keys at all refuses everything.
func RequireKey(keys map[[sha256.Size]byte]string) gin.HandlerFunc {
	return func(c *gin.Context) {
		scheme, token, _ := strings.Cut(c.GetHeader("Authorization"), " ")
		// Looking up the hash, not the key, leaves nothing useful for a timing attack to learn.
		name, ok := keys[sha256.Sum256([]byte(token))]
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			c.Header("WWW-Authenticate", "Bearer")
			c.AbortWithStatusJSON(http.StatusUnauthorized,
				dto.ErrorResponse{Error: "a valid API key is required", RequestID: GetRequestID(c)})
			return
		}
		c.Set(clientContext, name)
		c.Next()
	}
}
