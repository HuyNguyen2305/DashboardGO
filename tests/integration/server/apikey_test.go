//go:build integration

package server_test

import (
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"dashboardgo/internal/database"
	"dashboardgo/internal/daterange"
	"dashboardgo/internal/handler"
	"dashboardgo/internal/middleware"
	"dashboardgo/internal/repository"
	"dashboardgo/internal/service"
	"dashboardgo/tests/integration/testdb"
)

func TestEveryAPIRouteNeedsAKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pool, err := database.NewPool(context.Background(), database.PoolConfig{URL: testdb.StartMigrated(t), MaxConns: 4, MinConns: 1})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	dates := daterange.NewResolver(time.UTC, time.Now)
	plans := service.NewRecurringService(repository.NewRecurringRepository(pool, 5*time.Second, time.UTC), dates)
	router, err := handler.NewRouter(handler.RouterDeps{
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Auth:   middleware.RequireKey(map[[sha256.Size]byte]string{sha256.Sum256([]byte("test-key")): "test"}),
		Health: handler.NewHealthHandler(pool, time.Second),
		Dashboard: handler.NewDashboardHandler(
			service.NewDashboardService(repository.NewDashboardRepository(pool, 5*time.Second)).WithRecurring(plans), dates),
		Recurring: handler.NewRecurringHandler(plans, dates),
	})
	require.NoError(t, err)

	send := func(method, path, auth string) int {
		req := httptest.NewRequestWithContext(context.Background(), method, path, http.NoBody)
		req.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w.Code
	}
	for _, r := range router.Routes() { // the router's own list, so a route added later is covered too
		if r.Path == "/healthz" {
			assert.Equal(t, http.StatusOK, send(r.Method, r.Path, ""), "health stays open")
			continue
		}
		assert.Equal(t, http.StatusUnauthorized, send(r.Method, r.Path, ""), "%s %s without a key", r.Method, r.Path)
		assert.Equal(t, http.StatusUnauthorized, send(r.Method, r.Path, "Bearer nope"), "%s %s with a wrong key", r.Method, r.Path)
		assert.NotEqual(t, http.StatusUnauthorized, send(r.Method, r.Path, "Bearer test-key"), "%s %s with the key", r.Method, r.Path)
	}
	for _, path := range []string{"/api/v1/dashboard/stats", "/api/v1/recurring-plans"} {
		assert.Equal(t, http.StatusOK, send(http.MethodGet, path, "Bearer test-key"), path)
	}
}
