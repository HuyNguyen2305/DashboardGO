package reportsclient_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"dashboardgo/internal/model"
	"dashboardgo/internal/reportsclient"
)

func day(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }

// series answers recurring-invoices with one page holding rows.
func series(t *testing.T, rows string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/reports/recurring-invoices", r.URL.Path)
		assert.Equal(t, "active", r.URL.Query().Get("status"))
		_, _ = w.Write([]byte(`{"data":[` + rows + `],"page":{"limit":200,"has_more":false,"next_cursor":null}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func row(unit string, interval int, occurrences, startedOn, endsOn, total string) string {
	ends := "null"
	if endsOn != "" {
		ends = `"` + endsOn + `"`
	}
	return `{"repeats":{"unit":"` + unit + `","interval":` + itoa(interval) + `,"weekday":null,"occurrences":` + occurrences + `},
		"total_value":"` + total + `","started_on":"` + startedOn + `","ends_on":` + ends + `,"generated_through":null}`
}

// generated is r with its visits already placed through that day.
func generated(r, through string) string {
	return strings.Replace(r, `"generated_through":null`, `"generated_through":"`+through+`"`, 1)
}

func itoa(n int) string { return decimal.NewFromInt(int64(n)).String() }

func projected(t *testing.T, srv *httptest.Server, now time.Time, w model.Window) ([]model.MonthlyAmount, error) {
	t.Helper()
	f := reportsclient.NewRecurringForecaster(srv.URL, "test-key", time.UTC, func() time.Time { return now })
	return f.MonthlyRecurring(context.Background(), w)
}

func amounts(got []model.MonthlyAmount) map[string]string {
	out := map[string]string{}
	for _, m := range got {
		out[m.Month.Format("2006-01")] = m.Amount.StringFixed(2)
	}
	return out
}

func TestMonthlyRecurringProjection(t *testing.T) {
	now := day(time.October, 20)
	window := model.Window{From: day(time.October, 1), To: day(time.December, 1)}
	cases := []struct {
		name string
		row  string
		want map[string]string
	}{
		{"weekly, nothing known to be generated", row("week", 1, "null", "2026-10-05", "", "10.00"),
			map[string]string{"2026-10": "10.00", "2026-11": "50.00"}},
		{"a visit today counts when nothing is known to be generated", row("week", 1, "null", "2026-10-06", "", "10.00"),
			map[string]string{"2026-10": "20.00", "2026-11": "40.00"}},
		{"a visit on the generated-through day is left to the jobs", generated(row("week", 1, "null", "2026-10-06", "", "10.00"), "2026-10-20"),
			map[string]string{"2026-10": "10.00", "2026-11": "40.00"}},
		{"visits already generated are left to the jobs", generated(row("week", 1, "null", "2026-10-05", "", "10.00"), "2026-10-30"),
			map[string]string{"2026-11": "50.00"}},
		{"a stalled generator adds no past visits", generated(row("week", 1, "null", "2026-10-05", "", "10.00"), "2026-10-06"),
			map[string]string{"2026-10": "10.00", "2026-11": "50.00"}},
		{"generated past the window adds nothing", generated(row("week", 1, "null", "2026-10-05", "", "10.00"), "2027-01-31"),
			map[string]string{}},
		{"occurrences cap the visits from the start", row("week", 1, "8", "2026-10-05", "", "10.00"),
			map[string]string{"2026-10": "10.00", "2026-11": "40.00"}},
		{"a series that used up its occurrences adds nothing", row("week", 1, "3", "2026-10-05", "", "10.00"),
			map[string]string{}},
		{"the end date is inclusive", row("week", 1, "null", "2026-10-05", "2026-11-09", "10.00"),
			map[string]string{"2026-10": "10.00", "2026-11": "20.00"}},
		{"a year is 12 months", row("year", 1, "null", "2025-11-15", "", "100.00"),
			map[string]string{"2026-11": "100.00"}},
		{"months clamp to the month end", row("month", 1, "null", "2026-01-31", "", "5.00"),
			map[string]string{"2026-10": "5.00", "2026-11": "5.00"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := projected(t, series(t, tc.row), now, window)
			require.NoError(t, err)
			assert.Equal(t, tc.want, amounts(got))
		})
	}
}

func TestMonthlyRecurringSumsSeriesInMonthOrder(t *testing.T) {
	rows := generated(row("week", 1, "null", "2026-10-05", "", "10.00"), "2026-10-26") + "," + row("month", 1, "null", "2026-01-31", "", "7.00")
	got, err := projected(t, series(t, rows), day(time.October, 20), model.Window{From: day(time.October, 1), To: day(time.December, 1)})
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.True(t, got[0].Month.Before(got[1].Month))
	assert.Equal(t, map[string]string{"2026-10": "7.00", "2026-11": "57.00"}, amounts(got), "each series starts after its own date")
}

func TestMonthlyRecurringPastWindowNeedsNoCall(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"data":[],"page":{"has_more":false,"next_cursor":null}}`))
	}))
	defer srv.Close()

	got, err := projected(t, srv, day(time.October, 20), model.Window{From: day(time.September, 1), To: day(time.October, 1)})
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Zero(t, calls.Load(), "past visits are never projected")
}

func TestMonthlyRecurringFollowsPages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			_, _ = w.Write([]byte(`{"data":[` + row("month", 1, "null", "2026-01-15", "", "7.00") + `],"page":{"has_more":true,"next_cursor":"p2"}}`))
			return
		}
		assert.Equal(t, "p2", r.URL.Query().Get("cursor"))
		_, _ = w.Write([]byte(`{"data":[` + row("month", 1, "null", "2026-01-20", "", "3.00") + `],"page":{"has_more":false,"next_cursor":null}}`))
	}))
	defer srv.Close()

	got, err := projected(t, srv, day(time.October, 20), model.Window{From: day(time.November, 1), To: day(time.December, 1)})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"2026-11": "10.00"}, amounts(got))
}

func TestMonthlyRecurringErrors(t *testing.T) {
	window := model.Window{From: day(time.October, 1), To: day(time.December, 1)}
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"server error", http.StatusInternalServerError, `{"error":"boom"}`},
		{"bad json", http.StatusOK, `not json`},
		{"bad start date", http.StatusOK, `{"data":[` + row("week", 1, "null", "soon", "", "1.00") + `],"page":{"has_more":false}}`},
		{"bad end date", http.StatusOK, `{"data":[` + row("week", 1, "null", "2026-10-05", "later", "1.00") + `],"page":{"has_more":false}}`},
		{"bad generated-through date", http.StatusOK, `{"data":[` + generated(row("week", 1, "null", "2026-10-05", "", "1.00"), "never") + `],"page":{"has_more":false}}`},
		{"unknown unit", http.StatusOK, `{"data":[` + row("decade", 1, "null", "2026-10-05", "", "1.00") + `],"page":{"has_more":false}}`},
		{"zero interval", http.StatusOK, `{"data":[` + row("week", 0, "null", "2026-10-05", "", "1.00") + `],"page":{"has_more":false}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			_, err := projected(t, srv, day(time.October, 20), window)
			require.Error(t, err)
		})
	}
}
