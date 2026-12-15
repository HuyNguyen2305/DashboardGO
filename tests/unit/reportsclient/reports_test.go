package reportsclient_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"dashboardgo/internal/model"
	"dashboardgo/internal/reportsclient"
	"dashboardgo/tests/mocks"
)

var october = model.PeriodQuery{
	Start: time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC),
	End:   time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC),
}

func TestPaymentsByMethod(t *testing.T) {
	sums := map[string]string{
		"cash":  `{"count":2,"amount":"30.50"}`,
		"check": `{"count":0,"amount":"0.00"}`,
		"card":  `{"count":1,"amount":"148.56"}`,
		"other": `{"count":0,"amount":"0.00"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/reports/payments-collected", r.URL.Path)
		q := r.URL.Query()
		assert.Equal(t, "2026-10-01", q.Get("from"))
		assert.Equal(t, "2026-10-31", q.Get("to"), "End is exclusive, ReportsGO's to is inclusive")
		assert.Equal(t, "1", q.Get("limit"))
		_, _ = w.Write([]byte(`{"data":[],"summary":` + sums[q.Get("method")] + `}`))
	}))
	defer srv.Close()

	rows, err := paymentsByMethod(srv.URL, october)
	require.NoError(t, err)
	assert.Equal(t, []model.BreakdownRow{
		{Key: "cash", Count: 2, Amount: decimal.RequireFromString("30.50")},
		{Key: "check", Amount: decimal.RequireFromString("0.00")},
		{Key: "card", Count: 1, Amount: decimal.RequireFromString("148.56")},
		{Key: "other", Amount: decimal.RequireFromString("0.00")},
	}, rows)
}

func TestPaymentsByMethodErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"server error", http.StatusInternalServerError, `{"error":"boom"}`},
		{"bad json", http.StatusOK, `not json`},
		{"no summary", http.StatusOK, `{"data":[],"summary":null}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			_, err := paymentsByMethod(srv.URL, october)
			require.Error(t, err)
		})
	}
}

func TestPaymentsByMethodEmptyPeriodSkipsTheCall(t *testing.T) {
	rows, err := paymentsByMethod("http://127.0.0.1:1", model.PeriodQuery{Start: october.Start, End: october.Start})
	require.NoError(t, err)
	assert.Empty(t, rows)
}

func paymentsByMethod(base string, q model.PeriodQuery) ([]model.BreakdownRow, error) {
	return reportsclient.WithReports(nil, base).(interface {
		PaymentsByMethod(context.Context, model.PeriodQuery) ([]model.BreakdownRow, error)
	}).PaymentsByMethod(context.Background(), q)
}

func documentsByStatus(base string, q model.DocumentsQuery) ([]model.BreakdownRow, error) {
	return reportsclient.WithReports(nil, base).(interface {
		DocumentStatusBreakdown(context.Context, model.DocumentsQuery) ([]model.BreakdownRow, error)
	}).DocumentStatusBreakdown(context.Background(), q)
}

func TestDocumentStatusBreakdown(t *testing.T) {
	cases := []struct {
		docType, path string
		wantParams    []string
		wantKeys      []string
		sums          map[string]string
	}{
		{"invoice", "/api/v1/reports/invoices", []string{"draft", "sent", "paid", "void"},
			[]string{"draft", "sent", "paid", "void"}, map[string]string{"paid": `{"count":2,"total":"30.50"}`}},
		{"estimate", "/api/v1/reports/estimates", []string{"draft", "sent", "accepted", "declined"},
			[]string{"draft", "pending", "won", "lost"}, map[string]string{"accepted": `{"count":2,"total":"30.50"}`}},
	}
	for _, tc := range cases {
		t.Run(tc.docType, func(t *testing.T) {
			var mu sync.Mutex
			var asked []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.path, r.URL.Path)
				q := r.URL.Query()
				assert.Equal(t, "2026-10-01", q.Get("from"))
				assert.Equal(t, "2026-10-31", q.Get("to"))
				mu.Lock()
				asked = append(asked, q.Get("status"))
				mu.Unlock()
				sum, ok := tc.sums[q.Get("status")]
				if !ok {
					sum = `{"count":0,"total":"0.00"}`
				}
				_, _ = w.Write([]byte(`{"data":[],"summary":` + sum + `}`))
			}))
			defer srv.Close()

			rows, err := documentsByStatus(srv.URL, model.DocumentsQuery{DocType: tc.docType, Start: october.Start, End: october.End})
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.wantParams, asked)
			require.Len(t, rows, 4)
			var keys []string
			var total int64
			for _, r := range rows {
				keys = append(keys, r.Key)
				total += r.Count
			}
			assert.Equal(t, tc.wantKeys, keys)
			assert.EqualValues(t, 2, total)
			assert.True(t, decimal.RequireFromString("30.50").Equal(rows[2].Amount), "paid / won row carries the total")
		})
	}
}

func TestDocumentStatusBreakdownRejectsUnknownTypeAndSkipsEmptyPeriod(t *testing.T) {
	_, err := documentsByStatus("http://127.0.0.1:1", model.DocumentsQuery{DocType: "memo", Start: october.Start, End: october.End})
	require.Error(t, err)

	rows, err := documentsByStatus("http://127.0.0.1:1", model.DocumentsQuery{DocType: "invoice", Start: october.Start, End: october.Start})
	require.NoError(t, err)
	assert.Empty(t, rows)
}

func TestStatsOverridesRevenueAndCollected(t *testing.T) {
	dbRow := model.DashboardStats{
		Revenue: decimal.RequireFromString("1.00"), Collected: decimal.RequireFromString("2.00"),
		JobsCompleted: 7, NewJobsBookedOnline: decimal.RequireFromString("3.00"), TotalNewJobs: decimal.RequireFromString("4.00"),
	}
	cases := []struct {
		name    string
		q       model.StatsQuery
		status  int
		want    model.DashboardStats
		wantErr bool
		calls   int
	}{
		{"both replaced, the rest kept", model.StatsQuery{Start: october.Start, End: october.End}, http.StatusOK,
			model.DashboardStats{
				Revenue: decimal.RequireFromString("100.50"), Collected: decimal.RequireFromString("40.25"),
				JobsCompleted: 7, NewJobsBookedOnline: decimal.RequireFromString("3.00"), TotalNewJobs: decimal.RequireFromString("4.00"),
			}, false, 2},
		{"reports error", model.StatsQuery{Start: october.Start, End: october.End}, http.StatusInternalServerError,
			model.DashboardStats{}, true, 2},
		{"empty period keeps the database row", model.StatsQuery{Start: october.Start, End: october.Start}, http.StatusOK,
			dbRow, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var paths []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				paths = append(paths, r.URL.Path)
				mu.Unlock()
				w.WriteHeader(tc.status)
				if r.URL.Path == "/api/v1/reports/total-sales" {
					_, _ = w.Write([]byte(`{"summary":{"count":3,"amount":"100.50"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"summary":{"count":2,"amount":"40.25"}}`))
			}))
			defer srv.Close()

			repo := mocks.NewMockDashboardRepository(t)
			repo.EXPECT().Stats(mock.Anything, tc.q).Return(dbRow, nil).Once()
			got, err := reportsclient.WithReports(repo, srv.URL).Stats(context.Background(), tc.q)

			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
			}
			assert.Len(t, paths, tc.calls)
		})
	}
}
