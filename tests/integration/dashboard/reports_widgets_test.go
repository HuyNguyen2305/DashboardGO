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
		months := `["1.00","2.00","3.00","4.00","5.00","6.00","7.00","8.00","9.00","10.00","11.00","12.00"]`
		switch r.URL.Path {
		case "/api/v1/reports/invoiced-by-month":
			_, _ = w.Write([]byte(`{"year":2026,"months":` + months + `,"total":"78.00",
				"tax_months":["0.00","0.00","0.00","0.00","0.00","0.00","0.00","0.00","0.75","0.00","0.00","0.00"],"tax":"0.75"}`))
			return
		case "/api/v1/reports/service-lookup":
			total := `{"count":3,"invoice_value":"90.00"`
			if r.URL.Query().Get("status") == "cancelled" {
				total = `{"count":1,"invoice_value":"0.00"`
			}
			_, _ = w.Write([]byte(`{"data":[],"summary":` + total + `,"daily":[{"date":"2026-10-12","status":"confirmed","count":2},{"date":"2026-10-12","status":"cancelled","count":1}]}}`))
			return
		case "/api/v1/reports/recurring-invoices":
			_, _ = w.Write([]byte(`{"data":[{"repeats":{"unit":"month","interval":1,"weekday":null,"occurrences":null},
				"total_value":"7.00","started_on":"2026-01-15","ends_on":null,"generated_through":"2026-10-15"}],"page":{"limit":200,"has_more":false,"next_cursor":null}}`))
			return
		case "/api/v1/reports/accounts-aging":
			_, _ = w.Write([]byte(`{"data":[],"summary":{"count":2,"d_current":"30.00","d1_30":"40.00","d31_60":"0.00","d61_90":"0.00","d90_plus":"30.00",
				"total":"100.00","n_current":1,"n1_30":1,"n31_60":0,"n61_90":0,"n90_plus":1}}`))
			return
		case "/api/v1/reports/sales-breakdown":
			_, _ = w.Write([]byte(`{"data":[],"summary":{"count":0,"months":` + months + `,"total":"78.00"}}`))
			return
		}
		body := `{"count":0,"amount":"0.00","total":"0.00"}`
		switch {
		case r.URL.Path == "/api/v1/reports/payments-collected" && r.URL.Query().Get("method") == "":
			body = `{"count":5,"amount":"300.00"}`
		case r.URL.Query().Get("method") == "card":
			body = `{"count":3,"amount":"300.00"}`
		case r.URL.Path == "/api/v1/reports/new-jobs" && r.URL.Query().Get("status") != "":
			body = `{"count":2,"total":"60.00"}`
		case r.URL.Path == "/api/v1/reports/new-jobs":
			body = `{"count":3,"total":"90.00"}`
		case r.URL.Path == "/api/v1/reports/total-sales":
			body = `{"count":1,"amount":"541.25","tax":"41.25"}`
		case r.URL.Path == "/api/v1/reports/invoices" && r.URL.Query().Get("status") == "paid":
			body = `{"count":2,"total":"80.00"}`
		case r.URL.Path == "/api/v1/reports/estimates" && r.URL.Query().Get("status") == "accepted":
			body = `{"count":1,"total":"40.00"}`
		}
		_, _ = w.Write([]byte(`{"data":[],"summary":` + body + `}`))
	}))
	t.Cleanup(reports.Close)

	now := func() time.Time { return time.Date(2026, time.October, 12, 10, 0, 0, 0, businessTZ(t)) }
	dates := daterange.NewResolver(businessTZ(t), now)
	repo := reportsclient.WithReports(repository.NewDashboardRepository(env.pool, 5*time.Second), reports.URL, "test-key")
	router, err := handler.NewRouter(handler.RouterDeps{
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Health: handler.NewHealthHandler(env.pool, time.Second),
		Dashboard: handler.NewDashboardHandler(service.NewDashboardService(repo).
			WithRecurring(reportsclient.NewRecurringForecaster(reports.URL, "test-key", businessTZ(t), now)), dates),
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
	assert.Equal(t, "90.00", stats.TotalNewJobs)
	assert.Equal(t, "60.00", stats.NewJobsBookedOnline)
	assert.EqualValues(t, 3, stats.JobsCompleted, "service-lookup's count with status=completed")

	var revenue dto.YearSeriesResponse
	var forecast dto.SalesForecastResponse
	srvEnv := testEnv{srv: srv, pool: env.pool}
	srvEnv.getJSON(t, "/api/v1/dashboard/revenue-per-month", &revenue)
	srvEnv.getJSON(t, "/api/v1/dashboard/sales-forecast", &forecast)
	assert.Equal(t, "8.25", revenue.Months[8].Amount, "September is a whole month, less its tax")
	assert.Equal(t, "500.00", revenue.Months[9].Amount, "October is cut at now, from total-sales")
	assert.Equal(t, "0.00", revenue.Months[10].Amount, "months after now stay empty")
	assert.Equal(t, "12.00", forecast.Months[11].Amount)
	assert.Equal(t, "14.00", forecast.RecurringTotal, "Nov 15 and Dec 15 come from recurring-invoices; the Oct 15 visit is already a job")

	assert.Equal(t, "300.00", got.TotalAmount)
	assert.EqualValues(t, 3, got.TotalCount)
	assert.Equal(t, "card", got.Rows[0].Key)
	assert.Equal(t, 100.0, got.Rows[0].Percent)

	var invoices, estimates dto.BreakdownResponse
	srvEnv.getJSON(t, "/api/v1/dashboard/invoices", &invoices)
	srvEnv.getJSON(t, "/api/v1/dashboard/estimates", &estimates)

	assert.Equal(t, "80.00", invoices.TotalAmount)
	assert.EqualValues(t, 2, rowCount(invoices, "paid"))
	assert.Equal(t, "40.00", estimates.TotalAmount)
	assert.EqualValues(t, 1, rowCount(estimates, "won"))

	var jobs dto.JobsResponse
	srvEnv.getJSON(t, "/api/v1/dashboard/jobs", &jobs)
	assert.EqualValues(t, 3, rowCount(jobs.BreakdownResponse, "incomplete"))
	assert.EqualValues(t, 1, rowCount(jobs.BreakdownResponse, "canceled"))
	assert.EqualValues(t, 0, rowCount(jobs.BreakdownResponse, "workpool"), "ReportsGO has no workpool jobs")
	var incomplete int64
	for _, d := range jobs.Daily {
		incomplete += d.Counts["incomplete"]
	}
	assert.EqualValues(t, 2, incomplete, "the daily chart comes from summary.daily")

	var unassigned, someone dto.JobsResponse
	srvEnv.getJSON(t, "/api/v1/dashboard/jobs?staff_ids=unassigned", &unassigned)
	assert.Equal(t, jobs, unassigned, "every ReportsGO job is unassigned")
	srvEnv.getJSON(t, "/api/v1/dashboard/jobs?staff_ids=1", &someone)
	assert.Len(t, someone.Rows, len(jobs.Rows), "every status is still listed")
	assert.Zero(t, someone.TotalCount, "no ReportsGO job is assigned to anyone")
	for _, d := range someone.Daily {
		for status, n := range d.Counts {
			assert.Zero(t, n, "%s %s", d.Date, status)
		}
	}

	var aging dto.AgingResponse
	srvEnv.getJSON(t, "/api/v1/dashboard/invoices/aging", &aging)
	assert.Equal(t, "100.00", aging.TotalAmount)
	assert.EqualValues(t, 3, aging.TotalCount)
	assert.Len(t, aging.Rows, 5)
	assert.Equal(t, "current", aging.Rows[0].Key)
	assert.EqualValues(t, 1, aging.Rows[0].Count, "ReportsGO's not-yet-due invoices")
}

func rowCount(b dto.BreakdownResponse, key string) int64 {
	for _, r := range b.Rows {
		if r.Key == key {
			return r.Count
		}
	}
	return -1
}
