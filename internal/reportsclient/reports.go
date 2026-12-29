// Package reportsclient reads dashboard numbers from the ReportsGO HTTP API.
package reportsclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"dashboardgo/internal/model"
	"dashboardgo/internal/service"
)

const timeout = 5 * time.Second

// reportMethods are the methods ReportsGO knows. The widget's "stripe" row stays empty:
// ReportsGO files those payments under card or other.
var reportMethods = []string{"cash", "check", "card", "other"}

// statusPair maps a dashboard status key to the ReportsGO status that fills it.
// shortcut: ReportsGO has no failed, write_off or invoiced; those rows stay empty.
// Upgrade when ReportsGO reports them.
type statusPair struct{ key, report string }

var statuses = map[string]struct {
	path  string
	pairs []statusPair
}{
	model.DocTypeInvoice: {"invoices", []statusPair{{"draft", "draft"}, {"sent", "sent"}, {"partial_paid", "partial_paid"}, {"paid", "paid"}, {"void", "void"}}},
	model.DocTypeEstimate: {"estimates", []statusPair{
		{"draft", "draft"}, {"pending", "sent"}, {"won", "accepted"}, {"lost", "declined"},
	}},
}

// jobPairs maps the widget's job statuses to ReportsGO's (a comma-separated list is one multi-value filter).
// shortcut: ReportsGO has no reschedule, terminated or workpool, so those rows stay zero, and its jobs have no
// staff, so they all count as unassigned (see onlyStaff). A cancelled job adds no amount there. Upgrade when
// ReportsGO reports them.
var jobPairs = []statusPair{
	{"incomplete", "unconfirmed,confirmed"}, {"completed", "completed"}, {"canceled", "cancelled"},
}

var jobKeys = map[string]string{
	"unconfirmed": "incomplete", "confirmed": "incomplete", "completed": "completed", "cancelled": "canceled",
}

type reportsRepo struct {
	service.DashboardRepository
	base string
	key  string // sent with every request
	hc   *http.Client
}

// WithReports returns repo with the Payments, Invoices, Estimates, Jobs, Invoices Aging, Revenue per Month and Sales
// Forecast widget queries, and the whole Stats row, answered by ReportsGO at baseURL, called with key.
// ReportsGO reports on its own data, not repo's database, and everything else (Revenue by Staff, Active Services,
// Tags, Customers by Source) still reads repo, so those totals will not match these.
func WithReports(repo service.DashboardRepository, baseURL, key string) service.DashboardRepository {
	return reportsRepo{DashboardRepository: repo, base: baseURL, key: key, hc: &http.Client{Timeout: timeout}}
}

// PaymentsByMethod asks payments-collected once per method; the first page's summary holds the totals.
func (r reportsRepo) PaymentsByMethod(ctx context.Context, q model.PeriodQuery) ([]model.BreakdownRow, error) {
	pairs := make([]statusPair, len(reportMethods))
	for i, m := range reportMethods {
		pairs[i] = statusPair{m, m}
	}
	return r.rows(ctx, "payments-collected", "method", pairs, q.Start, q.End)
}

// DocumentStatusBreakdown asks the invoices or estimates report once per status.
func (r reportsRepo) DocumentStatusBreakdown(ctx context.Context, q model.DocumentsQuery) ([]model.BreakdownRow, error) {
	s, ok := statuses[q.DocType]
	if !ok {
		return nil, fmt.Errorf("reports: unknown document type %q", q.DocType)
	}
	return r.rows(ctx, s.path, "status", s.pairs, q.Start, q.End)
}

// dateRange turns the period [start, end) into ReportsGO's inclusive from and to dates. An end at midnight
// leaves that day out; an end cut at "now" keeps today, because a day is the finest cut ReportsGO has.
func dateRange(start, end time.Time) (from, to string) {
	return start.Format(time.DateOnly), end.Add(-time.Nanosecond).Format(time.DateOnly)
}

// Stats keeps the database's row and replaces Revenue (total-sales), Collected (payments-collected), the two
// New Jobs sums (new-jobs: jobs created in the period, cancelled ones included in the total) and Jobs Completed
// (service-lookup, by the day each job was completed).
// shortcut: ReportsGO has no completion time for jobs completed before it recorded one, so those never count.
// Booked Online is New Jobs with booked_online=true, cancelled ones left out.
// Revenue leaves out the sales tax in the invoices; Collected is the money received, tax included.
func (r reportsRepo) Stats(ctx context.Context, q model.StatsQuery) (model.DashboardStats, error) {
	stats, err := r.DashboardRepository.Stats(ctx, q)
	if err != nil || !q.End.After(q.Start) {
		return stats, err
	}
	from, to := dateRange(q.Start, q.End)
	v := url.Values{"from": {from}, "to": {to}, "limit": {"1"}}
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		stats.Revenue, err = r.revenue(ctx, v)
		return err
	})
	g.Go(func() (err error) {
		_, stats.Collected, err = r.summary(ctx, "payments-collected", v)
		return wrap("payments-collected", err)
	})
	g.Go(func() (err error) {
		_, stats.TotalNewJobs, err = r.summary(ctx, "new-jobs", v)
		return wrap("new-jobs", err)
	})
	g.Go(func() (err error) {
		online := url.Values{"from": {from}, "to": {to}, "limit": {"1"}, "status": {"unconfirmed,confirmed,completed"}, "booked_online": {"true"}}
		_, stats.NewJobsBookedOnline, err = r.summary(ctx, "new-jobs", online)
		return wrap("new-jobs booked online", err)
	})
	g.Go(func() (err error) {
		done := url.Values{"completed_from": {from}, "completed_to": {to}, "limit": {"1"}, "status": {"completed"}}
		stats.JobsCompleted, _, err = r.summary(ctx, "service-lookup", done)
		return wrap("service-lookup completed", err)
	})
	if err := g.Wait(); err != nil {
		return model.DashboardStats{}, err
	}
	return stats, nil
}

// onlyStaff reports whether f selects just staff members' jobs. ReportsGO has none: all its jobs are unassigned.
func onlyStaff(f model.StaffFilter) bool { return len(f.IDs) > 0 && !f.Unassigned }

// JobStatusBreakdown asks service-lookup once per mapped status.
func (r reportsRepo) JobStatusBreakdown(ctx context.Context, q model.JobsQuery) ([]model.BreakdownRow, error) {
	if onlyStaff(q.Staff) {
		return nil, nil
	}
	return r.rows(ctx, "service-lookup", "status", jobPairs, q.Start, q.End)
}

// JobDailyCounts reads service-lookup's daily counts, which ReportsGO groups by day in its own time zone.
func (r reportsRepo) JobDailyCounts(ctx context.Context, q model.JobsQuery) ([]model.DayStatusCount, error) {
	if onlyStaff(q.Staff) || !q.End.After(q.Start) {
		return nil, nil
	}
	from, to := dateRange(q.Start, q.End)
	var body struct {
		Summary *struct {
			Daily []struct {
				Date   string `json:"date"`
				Status string `json:"status"`
				Count  int64  `json:"count"`
			} `json:"daily"`
		} `json:"summary"`
	}
	v := url.Values{"from": {from}, "to": {to}, "limit": {"1"}}
	if err := r.getJSON(ctx, "service-lookup", v, &body); err != nil {
		return nil, wrap("service-lookup", err)
	}
	if body.Summary == nil {
		return nil, wrap("service-lookup", fmt.Errorf("no summary"))
	}
	var out []model.DayStatusCount
	for _, d := range body.Summary.Daily {
		key, ok := jobKeys[d.Status]
		if !ok {
			continue
		}
		day, err := time.Parse(time.DateOnly, d.Date)
		if err != nil {
			return nil, wrap("service-lookup", err)
		}
		out = append(out, model.DayStatusCount{Day: day, Status: key, Count: d.Count})
	}
	return out, nil
}

// InvoiceAging reads accounts-aging's summary as of q.AsOf (a local midnight, so Format gives the local date).
// ReportsGO ages by due date (invoice date plus its INVOICE_TERMS_DAYS): "current" is not yet due, the rest are days past due.
func (r reportsRepo) InvoiceAging(ctx context.Context, q model.AgingQuery) ([]model.BreakdownRow, error) {
	var body struct {
		Summary *struct {
			Current  decimal.Decimal `json:"d_current"`
			D1to30   decimal.Decimal `json:"d1_30"`
			D31to60  decimal.Decimal `json:"d31_60"`
			D61to90  decimal.Decimal `json:"d61_90"`
			D90Plus  decimal.Decimal `json:"d90_plus"`
			NCurrent int64           `json:"n_current"`
			N1to30   int64           `json:"n1_30"`
			N31to60  int64           `json:"n31_60"`
			N61to90  int64           `json:"n61_90"`
			N90Plus  int64           `json:"n90_plus"`
		} `json:"summary"`
	}
	v := url.Values{"as_of": {q.AsOf.Format(time.DateOnly)}, "limit": {"1"}}
	if err := r.getJSON(ctx, "accounts-aging", v, &body); err != nil {
		return nil, wrap("accounts-aging", err)
	}
	s := body.Summary
	if s == nil {
		return nil, wrap("accounts-aging", fmt.Errorf("no summary"))
	}
	return []model.BreakdownRow{
		{Key: "current", Count: s.NCurrent, Amount: s.Current},
		{Key: "1_30", Count: s.N1to30, Amount: s.D1to30},
		{Key: "31_60", Count: s.N31to60, Amount: s.D31to60},
		{Key: "61_90", Count: s.N61to90, Amount: s.D61to90},
		{Key: "90_plus", Count: s.N90Plus, Amount: s.D90Plus},
	}, nil
}

func wrap(path string, err error) error {
	if err != nil {
		return fmt.Errorf("reports %s: %w", path, err)
	}
	return nil
}

func (r reportsRepo) rows(ctx context.Context, path, param string, pairs []statusPair, start, end time.Time) ([]model.BreakdownRow, error) {
	if !end.After(start) { // an empty period; ReportsGO would reject to < from
		return nil, nil
	}
	from, to := dateRange(start, end)
	rows := make([]model.BreakdownRow, len(pairs))
	g, ctx := errgroup.WithContext(ctx)
	for i, p := range pairs {
		g.Go(func() error {
			v := url.Values{param: {p.report}, "from": {from}, "to": {to}, "limit": {"1"}}
			count, amount, err := r.summary(ctx, path, v)
			if err != nil {
				return fmt.Errorf("reports %s %s: %w", path, p.report, err)
			}
			rows[i] = model.BreakdownRow{Key: p.key, Count: count, Amount: amount}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return rows, nil
}

// getJSON GETs path with v and decodes the JSON body into out.
func (r reportsRepo) getJSON(ctx context.Context, path string, v url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base+"/api/v1/reports/"+path+"?"+v.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.key)
	resp, err := r.hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// summary reads the first page's totals. Payments name the sum "amount", invoices and estimates "total", service lookup "invoice_value".
func (r reportsRepo) summary(ctx context.Context, path string, v url.Values) (int64, decimal.Decimal, error) {
	var body struct {
		Summary *struct {
			Count  int64            `json:"count"`
			Amount *decimal.Decimal `json:"amount"`
			Total  *decimal.Decimal `json:"total"`
			Value  *decimal.Decimal `json:"invoice_value"`
		} `json:"summary"`
	}
	if err := r.getJSON(ctx, path, v, &body); err != nil {
		return 0, decimal.Zero, err
	}
	s := body.Summary
	switch {
	case s == nil:
		return 0, decimal.Zero, fmt.Errorf("no summary")
	case s.Amount != nil:
		return s.Count, *s.Amount, nil
	case s.Total != nil:
		return s.Count, *s.Total, nil
	case s.Value != nil:
		return s.Count, *s.Value, nil
	}
	return 0, decimal.Zero, fmt.Errorf("summary has no amount, total or invoice_value")
}

// revenue is what total-sales invoiced, less the sales tax in it. A ReportsGO too old to report the tax is an error,
// because its amounts cannot be told apart from revenue.
func (r reportsRepo) revenue(ctx context.Context, v url.Values) (decimal.Decimal, error) {
	var body struct {
		Summary *struct {
			Amount *decimal.Decimal `json:"amount"`
			Tax    *decimal.Decimal `json:"tax"`
		} `json:"summary"`
	}
	if err := r.getJSON(ctx, "total-sales", v, &body); err != nil {
		return decimal.Zero, fmt.Errorf("reports total-sales: %w", err)
	}
	if s := body.Summary; s != nil && s.Amount != nil && s.Tax != nil {
		return s.Amount.Sub(*s.Tax), nil
	}
	return decimal.Zero, fmt.Errorf("reports total-sales: summary has no amount or no tax")
}

// monthStarts lists the first day of each month of start's year, in start's location.
func monthStarts(start time.Time) [12]time.Time {
	var out [12]time.Time
	for i := range out {
		out[i] = time.Date(start.Year(), time.Month(i+1), 1, 0, 0, 0, 0, start.Location())
	}
	return out
}

// MonthlyRevenue reads the year's invoiced totals and takes the sales tax out; the month that q.End cuts short
// comes from total-sales, so invoices dated after End stay out as they do in the Stats row.
// shortcut: one calendar year per call (the widget's range), and the cut is by invoice date, not by the instant.
func (r reportsRepo) MonthlyRevenue(ctx context.Context, q model.MonthlyQuery) ([]model.MonthlyAmount, error) {
	if !q.End.After(q.Start) {
		return nil, nil
	}
	var body struct {
		Months    []decimal.Decimal `json:"months"`
		TaxMonths []decimal.Decimal `json:"tax_months"`
	}
	if err := r.getJSON(ctx, "invoiced-by-month", url.Values{"year": {strconv.Itoa(q.Start.Year())}}, &body); err != nil {
		return nil, fmt.Errorf("reports invoiced-by-month: %w", err)
	}
	if len(body.Months) != 12 || len(body.TaxMonths) != 12 {
		return nil, fmt.Errorf("reports invoiced-by-month: got %d months and %d tax months", len(body.Months), len(body.TaxMonths))
	}

	var out []model.MonthlyAmount
	for i, start := range monthStarts(q.Start) {
		next := start.AddDate(0, 1, 0)
		switch {
		case start.Before(q.Start) || !start.Before(q.End):
			continue
		case !next.After(q.End):
			out = append(out, model.MonthlyAmount{Month: start, Amount: body.Months[i].Sub(body.TaxMonths[i])})
		default: // End falls inside this month
			from, to := dateRange(start, q.End)
			amount, err := r.revenue(ctx, url.Values{"from": {from}, "to": {to}, "limit": {"1"}})
			if err != nil {
				return nil, err
			}
			out = append(out, model.MonthlyAmount{Month: start, Amount: amount})
		}
	}
	return out, nil
}

// MonthlyForecast reads the year's forecast totals from sales-breakdown, whose first-page summary holds one
// amount per month. ReportsGO also counts sent or paid invoices that have no job; the database query does not.
func (r reportsRepo) MonthlyForecast(ctx context.Context, q model.MonthlyQuery) ([]model.MonthlyAmount, error) {
	if !q.End.After(q.Start) {
		return nil, nil
	}
	v := url.Values{"type": {"forecast"}, "by": {"client"}, "year": {strconv.Itoa(q.Start.Year())}, "limit": {"1"}}
	var body struct {
		Summary *struct {
			Months []decimal.Decimal `json:"months"`
		} `json:"summary"`
	}
	if err := r.getJSON(ctx, "sales-breakdown", v, &body); err != nil {
		return nil, fmt.Errorf("reports sales-breakdown: %w", err)
	}
	if body.Summary == nil || len(body.Summary.Months) != 12 {
		return nil, fmt.Errorf("reports sales-breakdown: no monthly summary")
	}

	var out []model.MonthlyAmount
	for i, start := range monthStarts(q.Start) {
		if !start.Before(q.Start) && start.Before(q.End) {
			out = append(out, model.MonthlyAmount{Month: start, Amount: body.Summary.Months[i]})
		}
	}
	return out, nil
}
