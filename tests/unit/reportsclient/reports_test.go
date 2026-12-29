package reportsclient_test

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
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
	return reportsclient.WithReports(nil, base, "test-key").(interface {
		PaymentsByMethod(context.Context, model.PeriodQuery) ([]model.BreakdownRow, error)
	}).PaymentsByMethod(context.Background(), q)
}

func documentsByStatus(base string, q model.DocumentsQuery) ([]model.BreakdownRow, error) {
	return reportsclient.WithReports(nil, base, "test-key").(interface {
		DocumentStatusBreakdown(context.Context, model.DocumentsQuery) ([]model.BreakdownRow, error)
	}).DocumentStatusBreakdown(context.Background(), q)
}

func TestDocumentStatusBreakdown(t *testing.T) {
	cases := []struct {
		docType, path string
		wantParams    []string
		wantKeys      []string
		sums          map[string]string
		paidAt        int // index of the paid / won row
	}{
		{"invoice", "/api/v1/reports/invoices", []string{"draft", "sent", "partial_paid", "paid", "void"},
			[]string{"draft", "sent", "partial_paid", "paid", "void"}, map[string]string{"paid": `{"count":2,"total":"30.50"}`}, 3},
		{"estimate", "/api/v1/reports/estimates", []string{"draft", "sent", "accepted", "declined"},
			[]string{"draft", "pending", "won", "lost"}, map[string]string{"accepted": `{"count":2,"total":"30.50"}`}, 2},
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
			require.Len(t, rows, len(tc.wantKeys))
			var keys []string
			var total int64
			for _, r := range rows {
				keys = append(keys, r.Key)
				total += r.Count
			}
			assert.Equal(t, tc.wantKeys, keys)
			assert.EqualValues(t, 2, total)
			assert.True(t, decimal.RequireFromString("30.50").Equal(rows[tc.paidAt].Amount), "paid / won row carries the total")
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
				JobsCompleted: 6, NewJobsBookedOnline: decimal.RequireFromString("60.00"), TotalNewJobs: decimal.RequireFromString("90.00"),
			}, false, 5},
		{"reports error", model.StatsQuery{Start: october.Start, End: october.End}, http.StatusInternalServerError,
			model.DashboardStats{}, true, -1}, // a failed call cancels the others, so how many land varies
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
				if r.URL.Path == "/api/v1/reports/service-lookup" {
					assert.Equal(t, "completed", r.URL.Query().Get("status"))
					assert.Equal(t, "2026-10-01", r.URL.Query().Get("completed_from"))
					assert.Equal(t, "2026-10-31", r.URL.Query().Get("completed_to"))
					assert.Empty(t, r.URL.Query().Get("from"), "the scheduled day is not what counts")
					assert.Empty(t, r.URL.Query().Get("to"))
					_, _ = w.Write([]byte(`{"summary":{"count":6,"invoice_value":"300.00"}}`))
					return
				}
				if r.URL.Path == "/api/v1/reports/new-jobs" {
					assert.Equal(t, "2026-10-31", r.URL.Query().Get("to"))
					total := "90.00"
					if r.URL.Query().Get("status") != "" {
						assert.Equal(t, "unconfirmed,confirmed,completed", r.URL.Query().Get("status"))
						assert.Equal(t, "true", r.URL.Query().Get("booked_online"), "the online sum asks for online jobs")
						total = "60.00"
					} else {
						assert.Empty(t, r.URL.Query().Get("booked_online"), "the total counts every job")
					}
					_, _ = w.Write([]byte(`{"summary":{"count":4,"total":"` + total + `"}}`))
					return
				}
				if r.URL.Path == "/api/v1/reports/total-sales" {
					_, _ = w.Write([]byte(`{"summary":{"count":3,"amount":"108.75","tax":"8.25"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"summary":{"count":2,"amount":"40.25"}}`))
			}))
			defer srv.Close()

			repo := mocks.NewMockDashboardRepository(t)
			repo.EXPECT().Stats(mock.Anything, tc.q).Return(dbRow, nil).Once()
			got, err := reportsclient.WithReports(repo, srv.URL, "test-key").Stats(context.Background(), tc.q)

			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
			}
			if tc.calls >= 0 {
				assert.Len(t, paths, tc.calls)
			}
		})
	}
}

func TestStatsPeriodCutAtNowKeepsToday(t *testing.T) {
	cases := []struct {
		name   string
		end    time.Time
		wantTo string
	}{
		{"mid-day end keeps today", time.Date(2026, time.October, 12, 10, 0, 0, 0, time.UTC), "2026-10-12"},
		{"first morning of a month", time.Date(2026, time.November, 1, 3, 0, 0, 0, time.UTC), "2026-11-01"},
		{"midnight end leaves that day out", october.End, "2026-10-31"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu sync.Mutex
				to string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// every call, Jobs Completed's too (completed_to), cuts the period at the same day
				got := cmp.Or(r.URL.Query().Get("to"), r.URL.Query().Get("completed_to"))
				mu.Lock()
				defer mu.Unlock()
				if to != "" {
					assert.Equal(t, to, got)
				}
				to = got
				_, _ = w.Write([]byte(`{"summary":{"count":1,"amount":"1.00","tax":"0.00"}}`))
			}))
			defer srv.Close()

			q := model.StatsQuery{Start: october.Start, End: tc.end}
			repo := mocks.NewMockDashboardRepository(t)
			repo.EXPECT().Stats(mock.Anything, q).Return(model.DashboardStats{}, nil).Once()
			_, err := reportsclient.WithReports(repo, srv.URL, "test-key").Stats(context.Background(), q)
			require.NoError(t, err)
			assert.Equal(t, tc.wantTo, to)
		})
	}
}

func monthly(t *testing.T, srv *httptest.Server, q model.MonthlyQuery) ([]model.MonthlyAmount, []model.MonthlyAmount, error) {
	t.Helper()
	repo := reportsclient.WithReports(nil, srv.URL, "test-key")
	rev, err := repo.MonthlyRevenue(context.Background(), q)
	if err != nil {
		return nil, nil, err
	}
	fc, err := repo.MonthlyForecast(context.Background(), q)
	return rev, fc, err
}

func TestMonthlySeries(t *testing.T) {
	months := `["1.00","2.00","3.00","4.00","5.00","6.00","7.00","8.00","9.00","10.00","11.00","12.00"]`
	var totalSalesTo string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/reports/invoiced-by-month":
			assert.Equal(t, "2026", r.URL.Query().Get("year"))
			_, _ = w.Write([]byte(`{"year":2026,"months":` + months + `,"total":"78.00","tax_months":["0.00","0.00","0.00","0.00","0.00","0.00","0.00","0.00","0.75","0.00","0.00","2.00"],"tax":"2.75"}`))
		case "/api/v1/reports/total-sales":
			assert.Equal(t, "2026-10-01", r.URL.Query().Get("from"))
			totalSalesTo = r.URL.Query().Get("to")
			_, _ = w.Write([]byte(`{"summary":{"count":1,"amount":"5.00","tax":"0.50"}}`))
		case "/api/v1/reports/sales-breakdown":
			q := r.URL.Query()
			assert.Equal(t, "forecast", q.Get("type"))
			assert.Equal(t, "client", q.Get("by"))
			assert.Equal(t, "2026", q.Get("year"))
			_, _ = w.Write([]byte(`{"data":[],"summary":{"count":0,"months":` + months + `,"total":"78.00"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	jan1 := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	t.Run("a whole year", func(t *testing.T) {
		rev, fc, err := monthly(t, srv, model.MonthlyQuery{Start: jan1, End: jan1.AddDate(1, 0, 0)})
		require.NoError(t, err)
		require.Len(t, rev, 12)
		require.Len(t, fc, 12)
		assert.Equal(t, jan1, rev[0].Month)
		assert.True(t, decimal.RequireFromString("10.00").Equal(rev[11].Amount), "12.00 less 2.00 tax")
		assert.True(t, decimal.RequireFromString("12.00").Equal(fc[11].Amount))
	})

	t.Run("a year cut at now: whole months, then the cut month from total-sales", func(t *testing.T) {
		now := time.Date(2026, time.October, 12, 10, 0, 0, 0, time.UTC)
		rev, _, err := monthly(t, srv, model.MonthlyQuery{Start: jan1, End: now})
		require.NoError(t, err)
		require.Len(t, rev, 10, "January to October; later months are left out")
		assert.True(t, decimal.RequireFromString("8.25").Equal(rev[8].Amount), "September is whole, less its tax")
		assert.True(t, decimal.RequireFromString("4.50").Equal(rev[9].Amount), "October is cut at now")
		assert.Equal(t, "2026-10-12", totalSalesTo)
	})

	t.Run("an empty period makes no call", func(t *testing.T) {
		rev, fc, err := monthly(t, srv, model.MonthlyQuery{Start: jan1, End: jan1})
		require.NoError(t, err)
		assert.Empty(t, rev)
		assert.Empty(t, fc)
	})

	t.Run("a ReportsGO that does not report the tax is an error", func(t *testing.T) {
		old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"year":2026,"months":` + months + `,"total":"78.00","summary":{"count":1,"amount":"4.50"}}`))
		}))
		defer old.Close()
		_, _, err := monthly(t, old, model.MonthlyQuery{Start: jan1, End: jan1.AddDate(1, 0, 0)})
		require.ErrorContains(t, err, "tax")
		_, _, err = monthly(t, old, model.MonthlyQuery{Start: jan1, End: jan1.AddDate(0, 0, 5)}) // only the cut month
		require.ErrorContains(t, err, "tax")
	})

	t.Run("a failing report is an error", func(t *testing.T) {
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
		defer bad.Close()
		_, _, err := monthly(t, bad, model.MonthlyQuery{Start: jan1, End: jan1.AddDate(1, 0, 0)})
		require.Error(t, err)
	})
}

func invoiceAging(base string, q model.AgingQuery) ([]model.BreakdownRow, error) {
	return reportsclient.WithReports(nil, base, "test-key").(interface {
		InvoiceAging(context.Context, model.AgingQuery) ([]model.BreakdownRow, error)
	}).InvoiceAging(context.Background(), q)
}

func TestInvoiceAging(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/reports/accounts-aging", r.URL.Path)
		assert.Equal(t, "2026-10-12", r.URL.Query().Get("as_of"))
		assert.Equal(t, "1", r.URL.Query().Get("limit"))
		_, _ = w.Write([]byte(`{"data":[],"summary":{"count":2,"d_current":"4.00","d1_30":"70.00","d31_60":"5.50","d61_90":"0.00",
			"d90_plus":"9.00","total":"88.50","n_current":1,"n1_30":3,"n31_60":1,"n61_90":0,"n90_plus":2}}`))
	}))
	defer srv.Close()

	rows, err := invoiceAging(srv.URL, model.AgingQuery{AsOf: time.Date(2026, time.October, 12, 0, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	assert.Equal(t, []model.BreakdownRow{
		{Key: "current", Count: 1, Amount: decimal.RequireFromString("4.00")},
		{Key: "1_30", Count: 3, Amount: decimal.RequireFromString("70.00")},
		{Key: "31_60", Count: 1, Amount: decimal.RequireFromString("5.50")},
		{Key: "61_90", Amount: decimal.RequireFromString("0.00")},
		{Key: "90_plus", Count: 2, Amount: decimal.RequireFromString("9.00")},
	}, rows)
}

func TestInvoiceAgingErrors(t *testing.T) {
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

			_, err := invoiceAging(srv.URL, model.AgingQuery{AsOf: time.Now()})
			require.Error(t, err)
		})
	}
}

func jobsRepo(base string) interface {
	JobStatusBreakdown(context.Context, model.JobsQuery) ([]model.BreakdownRow, error)
	JobDailyCounts(context.Context, model.JobsQuery) ([]model.DayStatusCount, error)
} {
	return reportsclient.WithReports(nil, base, "test-key").(interface {
		JobStatusBreakdown(context.Context, model.JobsQuery) ([]model.BreakdownRow, error)
		JobDailyCounts(context.Context, model.JobsQuery) ([]model.DayStatusCount, error)
	})
}

var octoberJobs = model.JobsQuery{Start: october.Start, End: october.End}

func TestJobStatusBreakdown(t *testing.T) {
	sums := map[string]string{
		"unconfirmed,confirmed": `{"count":5,"invoice_value":"500.00"}`,
		"completed":             `{"count":2,"invoice_value":"80.00"}`,
		"cancelled":             `{"count":1,"invoice_value":"0.00"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/reports/service-lookup", r.URL.Path)
		q := r.URL.Query()
		assert.Equal(t, "2026-10-01", q.Get("from"))
		assert.Equal(t, "2026-10-31", q.Get("to"))
		assert.Empty(t, q.Get("staff_ids"), "ReportsGO has no staff")
		_, _ = w.Write([]byte(`{"data":[],"summary":` + sums[q.Get("status")] + `}`))
	}))
	defer srv.Close()

	rows, err := jobsRepo(srv.URL).JobStatusBreakdown(context.Background(), octoberJobs)
	require.NoError(t, err)
	assert.Equal(t, []model.BreakdownRow{
		{Key: "incomplete", Count: 5, Amount: decimal.RequireFromString("500.00")},
		{Key: "completed", Count: 2, Amount: decimal.RequireFromString("80.00")},
		{Key: "canceled", Count: 1, Amount: decimal.RequireFromString("0.00")},
	}, rows)

	rows, err = jobsRepo(srv.URL).JobStatusBreakdown(context.Background(), model.JobsQuery{Start: october.Start, End: october.Start})
	require.NoError(t, err)
	assert.Empty(t, rows, "an empty period skips the call")
}

func TestJobDailyCounts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "2026-10-31", r.URL.Query().Get("to"))
		_, _ = w.Write([]byte(`{"data":[],"summary":{"count":4,"daily":[
			{"date":"2026-10-02","status":"unconfirmed","count":1},
			{"date":"2026-10-02","status":"confirmed","count":2},
			{"date":"2026-10-03","status":"cancelled","count":1}]}}`))
	}))
	defer srv.Close()

	got, err := jobsRepo(srv.URL).JobDailyCounts(context.Background(), octoberJobs)
	require.NoError(t, err)
	day := func(d int) time.Time { return time.Date(2026, time.October, d, 0, 0, 0, 0, time.UTC) }
	assert.Equal(t, []model.DayStatusCount{
		{Day: day(2), Status: "incomplete", Count: 1},
		{Day: day(2), Status: "incomplete", Count: 2},
		{Day: day(3), Status: "canceled", Count: 1},
	}, got, "ReportsGO's unconfirmed and confirmed are both incomplete; the service adds them per day")
}

func TestJobsStaffFilter(t *testing.T) {
	cases := []struct {
		name    string
		staff   model.StaffFilter
		wantAll bool
	}{
		{"no filter", model.StaffFilter{}, true},
		{"unassigned", model.StaffFilter{Unassigned: true}, true},
		{"unassigned and a staff member", model.StaffFilter{IDs: []int64{9}, Unassigned: true}, true},
		{"only staff members", model.StaffFilter{IDs: []int64{9, 10}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				_, _ = w.Write([]byte(`{"data":[],"summary":{"count":4,"invoice_value":"40.00","daily":[{"date":"2026-10-02","status":"completed","count":4}]}}`))
			}))
			defer srv.Close()
			q := octoberJobs
			q.Staff = tc.staff

			rows, err := jobsRepo(srv.URL).JobStatusBreakdown(context.Background(), q)
			require.NoError(t, err)
			daily, err := jobsRepo(srv.URL).JobDailyCounts(context.Background(), q)
			require.NoError(t, err)

			if tc.wantAll {
				assert.Len(t, rows, 3)
				assert.Len(t, daily, 1)
				return
			}
			assert.Empty(t, rows, "no ReportsGO job is assigned to anyone")
			assert.Empty(t, daily)
			assert.Zero(t, calls.Load(), "the answer is known without a call")
		})
	}
}

func TestJobsErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"server error", http.StatusInternalServerError, `{"error":"boom"}`},
		{"bad json", http.StatusOK, `not json`},
		{"no summary", http.StatusOK, `{"data":[],"summary":null}`},
		{"bad date", http.StatusOK, `{"summary":{"daily":[{"date":"x","status":"completed","count":1}]}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			_, err := jobsRepo(srv.URL).JobDailyCounts(context.Background(), octoberJobs)
			require.Error(t, err)
			if tc.name != "bad date" {
				_, err = jobsRepo(srv.URL).JobStatusBreakdown(context.Background(), octoberJobs)
				require.Error(t, err)
			}
		})
	}
}
