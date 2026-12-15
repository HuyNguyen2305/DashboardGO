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

// WithReports returns repo with the Payments, Invoices and Estimates widget queries answered by ReportsGO at baseURL.
// Everything else, the Stats row included, still reads repo, so those totals can differ from these widgets.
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

func (r reportsRepo) rows(ctx context.Context, path, param string, pairs []statusPair, start, end time.Time) ([]model.BreakdownRow, error) {
	if !end.After(start) { // an empty period; ReportsGO would reject to < from
		return nil, nil
	}
	from, to := start.Format(time.DateOnly), end.AddDate(0, 0, -1).Format(time.DateOnly)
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
