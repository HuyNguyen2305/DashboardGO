//go:build integration

package dashboard_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"dashboardgo/internal/daterange"
	"dashboardgo/internal/dto"
	"dashboardgo/internal/handler"
	"dashboardgo/internal/reportsclient"
	"dashboardgo/internal/repository"
	"dashboardgo/internal/service"
)

// The Payments, Invoices and Estimates widgets read ReportsGO when it is configured; every other widget still reads the database.
func TestWidgetsFromReportsAPI(t *testing.T) {
	env := newEnv(t)
	reports := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := `{"count":0,"amount":"0.00","total":"0.00"}`
		switch {
		case r.URL.Path == "/api/v1/reports/payments-collected" && r.URL.Query().Get("method") == "":
			body = `{"count":5,"amount":"300.00"}`
		case r.URL.Query().Get("method") == "card":
			body = `{"count":3,"amount":"300.00"}`
		case r.URL.Path == "/api/v1/reports/total-sales":
			body = `{"count":1,"amount":"500.00"}`
		case r.URL.Path == "/api/v1/reports/invoices" && r.URL.Query().Get("status") == "paid":
			body = `{"count":2,"total":"80.00"}`
		case r.URL.Path == "/api/v1/reports/estimates" && r.URL.Query().Get("status") == "accepted":
			body = `{"count":1,"total":"40.00"}`
		}
		_, _ = w.Write([]byte(`{"data":[],"summary":` + body + `}`))
	}))
	t.Cleanup(reports.Close)

	dates := daterange.NewResolver(businessTZ(t), func() time.Time { return time.Date(2026, time.October, 12, 10, 0, 0, 0, businessTZ(t)) })
	repo := reportsclient.WithReports(repository.NewDashboardRepository(env.pool, 5*time.Second), reports.URL)
	router, err := handler.NewRouter(handler.RouterDeps{
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Health:    handler.NewHealthHandler(env.pool, time.Second),
		Dashboard: handler.NewDashboardHandler(service.NewDashboardService(repo), dates),
	})
	require.NoError(t, err)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	var got dto.BreakdownResponse
	testEnv{srv: srv, pool: env.pool}.getJSON(t, "/api/v1/dashboard/payments", &got)

	var stats dto.StatsResponse
	testEnv{srv: srv, pool: env.pool}.getJSON(t, "/api/v1/dashboard/stats", &stats)
	assert.Equal(t, "500.00", stats.Revenue)
	assert.Equal(t, "300.00", stats.Collected)

	assert.Equal(t, "300.00", got.TotalAmount)
	assert.EqualValues(t, 3, got.TotalCount)
	assert.Equal(t, "card", got.Rows[0].Key)
	assert.Equal(t, 100.0, got.Rows[0].Percent)

	var invoices, estimates dto.BreakdownResponse
	srvEnv := testEnv{srv: srv, pool: env.pool}
	srvEnv.getJSON(t, "/api/v1/dashboard/invoices", &invoices)
	srvEnv.getJSON(t, "/api/v1/dashboard/estimates", &estimates)

	assert.Equal(t, "80.00", invoices.TotalAmount)
	assert.EqualValues(t, 2, rowCount(invoices, "paid"))
	assert.Equal(t, "40.00", estimates.TotalAmount)
	assert.EqualValues(t, 1, rowCount(estimates, "won"))
}

func rowCount(b dto.BreakdownResponse, key string) int64 {
	for _, r := range b.Rows {
		if r.Key == key {
			return r.Count
		}
	}
	return -1
}
