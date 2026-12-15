// Package reportsclient reads dashboard numbers from the ReportsGO HTTP API.
package reportsclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
// shortcut: ReportsGO has no partial_paid, failed, write_off or invoiced; those rows stay empty.
// Upgrade when ReportsGO reports them.
type statusPair struct{ key, report string }

var statuses = map[string]struct {
	path  string
	pairs []statusPair
}{
	model.DocTypeInvoice: {"invoices", []statusPair{{"draft", "draft"}, {"sent", "sent"}, {"paid", "paid"}, {"void", "void"}}},
	model.DocTypeEstimate: {"estimates", []statusPair{
		{"draft", "draft"}, {"pending", "sent"}, {"won", "accepted"}, {"lost", "declined"},
	}},
}

type reportsRepo struct {
	service.DashboardRepository
	base string
	hc   *http.Client
}

// WithReports returns repo with the Payments, Invoices and Estimates widget queries, and the Stats row's Revenue
// and Collected, answered by ReportsGO at baseURL.
// ReportsGO reports on its own data, not repo's database, and everything else (the rest of the Stats row, Invoices
// Aging) still reads repo, so those totals will not match these.
func WithReports(repo service.DashboardRepository, baseURL string) service.DashboardRepository {
	return reportsRepo{DashboardRepository: repo, base: baseURL, hc: &http.Client{Timeout: timeout}}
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

// dateRange turns the period [start, end) into ReportsGO's inclusive from and to dates.
func dateRange(start, end time.Time) (from, to string) {
	return start.Format(time.DateOnly), end.AddDate(0, 0, -1).Format(time.DateOnly)
}

// Stats keeps the database's row and replaces Revenue (total-sales) and Collected (payments-collected).
// shortcut: Revenue is the invoice total, which equals the subtotal only while the portal has no tax; revisit if tax is added.
func (r reportsRepo) Stats(ctx context.Context, q model.StatsQuery) (model.DashboardStats, error) {
	stats, err := r.DashboardRepository.Stats(ctx, q)
	if err != nil || !q.End.After(q.Start) {
		return stats, err
	}
	from, to := dateRange(q.Start, q.End)
	v := url.Values{"from": {from}, "to": {to}, "limit": {"1"}}
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		_, stats.Revenue, err = r.summary(ctx, "total-sales", v)
		return wrap("total-sales", err)
	})
	g.Go(func() (err error) {
		_, stats.Collected, err = r.summary(ctx, "payments-collected", v)
		return wrap("payments-collected", err)
	})
	if err := g.Wait(); err != nil {
		return model.DashboardStats{}, err
	}
	return stats, nil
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

// summary reads the first page's totals. Payments name the sum "amount", invoices and estimates "total".
func (r reportsRepo) summary(ctx context.Context, path string, v url.Values) (int64, decimal.Decimal, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.base+"/api/v1/reports/"+path+"?"+v.Encode(), nil)
	if err != nil {
		return 0, decimal.Zero, err
	}
	resp, err := r.hc.Do(req)
	if err != nil {
		return 0, decimal.Zero, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, decimal.Zero, fmt.Errorf("status %d", resp.StatusCode)
	}
	var body struct {
		Summary *struct {
			Count  int64            `json:"count"`
			Amount *decimal.Decimal `json:"amount"`
			Total  *decimal.Decimal `json:"total"`
		} `json:"summary"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return 0, decimal.Zero, fmt.Errorf("decode: %w", err)
	}
	s := body.Summary
	switch {
	case s == nil:
		return 0, decimal.Zero, fmt.Errorf("no summary")
	case s.Amount != nil:
		return s.Count, *s.Amount, nil
	case s.Total != nil:
		return s.Count, *s.Total, nil
	}
	return 0, decimal.Zero, fmt.Errorf("summary has no amount or total")
}
