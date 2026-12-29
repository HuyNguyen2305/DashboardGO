package reportsclient

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"dashboardgo/internal/model"
	"dashboardgo/internal/recurrence"
	"dashboardgo/internal/service"
)

type recurringForecaster struct {
	reportsRepo
	loc *time.Location
	now func() time.Time
}

// NewRecurringForecaster projects the active recurring series of ReportsGO at baseURL, called with key, into the Sales Forecast.
// ReportsGO's own forecast already counts the series visits that exist as jobs, so only the visits after each series'
// generated-through date are projected here, in the business zone loc.
// shortcut: a year repeats as 12 months, and a series edited visit by visit is projected as if it ran untouched.
// Upgrade when ReportsGO lists the visits themselves.
func NewRecurringForecaster(baseURL, key string, loc *time.Location, now func() time.Time) service.RecurringForecaster {
	return recurringForecaster{
		reportsRepo: reportsRepo{base: baseURL, key: key, hc: &http.Client{Timeout: timeout}},
		loc:         loc, now: now,
	}
}

// seriesRow is the part of a recurring-invoices row the projection needs.
type seriesRow struct {
	Repeats struct {
		Unit        string `json:"unit"`
		Interval    int    `json:"interval"`
		Occurrences *int   `json:"occurrences"`
	} `json:"repeats"`
	TotalValue       decimal.Decimal `json:"total_value"`
	StartedOn        string          `json:"started_on"`
	EndsOn           *string         `json:"ends_on"`
	GeneratedThrough *string         `json:"generated_through"` // null when nothing is known to be generated
}

// MonthlyRecurring sums, per month of the window, the value of the projected visits of every active series.
// Only months with visits appear, in order, as the local plans' forecaster does.
func (f recurringForecaster) MonthlyRecurring(ctx context.Context, w model.Window) ([]model.MonthlyAmount, error) {
	y, m, d := f.now().In(f.loc).Date()
	from := time.Date(y, m, d, 0, 0, 0, 0, f.loc)
	if w.From.After(from) {
		from = w.From
	}
	out := []model.MonthlyAmount{}
	if !from.Before(w.To) {
		return out, nil
	}

	rows, err := f.activeSeries(ctx)
	if err != nil {
		return nil, err
	}
	byMonth := map[time.Time]decimal.Decimal{}
	for _, row := range rows {
		visits, err := f.visits(row, from, w.To)
		if err != nil {
			return nil, err
		}
		for _, v := range visits {
			month := time.Date(v.Date.Year(), v.Date.Month(), 1, 0, 0, 0, 0, f.loc)
			byMonth[month] = byMonth[month].Add(row.TotalValue)
		}
	}
	for month, amount := range byMonth {
		out = append(out, model.MonthlyAmount{Month: month, Amount: amount})
	}
	slices.SortFunc(out, func(a, b model.MonthlyAmount) int { return a.Month.Compare(b.Month) })
	return out, nil
}

// visits lists the series' visits in [from, to) that are not jobs yet, cut at its occurrence count.
func (f recurringForecaster) visits(row seriesRow, from, to time.Time) ([]recurrence.Occurrence, error) {
	rule := recurrence.Rule{Unit: recurrence.Unit(row.Repeats.Unit), Count: row.Repeats.Interval}
	if row.Repeats.Unit == "year" {
		rule.Unit, rule.Count = recurrence.Month, row.Repeats.Interval*12
	}
	var err error
	if rule.Start, err = time.ParseInLocation(time.DateOnly, row.StartedOn, f.loc); err != nil {
		return nil, fmt.Errorf("reports recurring-invoices: started_on: %w", err)
	}
	if row.EndsOn != nil {
		end, err := time.ParseInLocation(time.DateOnly, *row.EndsOn, f.loc)
		if err != nil {
			return nil, fmt.Errorf("reports recurring-invoices: ends_on: %w", err)
		}
		rule.End = &end
	}
	if row.GeneratedThrough != nil {
		through, err := time.ParseInLocation(time.DateOnly, *row.GeneratedThrough, f.loc)
		if err != nil {
			return nil, fmt.Errorf("reports recurring-invoices: generated_through: %w", err)
		}
		if next := through.AddDate(0, 0, 1); next.After(from) {
			from = next
		}
	}
	if err := rule.Validate(); err != nil {
		return nil, fmt.Errorf("reports recurring-invoices: %w", err)
	}

	var out []recurrence.Occurrence
	for _, v := range rule.Between(from, to) {
		if row.Repeats.Occurrences != nil && v.Index >= *row.Repeats.Occurrences {
			break
		}
		out = append(out, v)
	}
	return out, nil
}

// activeSeries reads every active recurring invoice, following the report's pages.
func (f recurringForecaster) activeSeries(ctx context.Context) ([]seriesRow, error) {
	var rows []seriesRow
	cursor := ""
	for {
		v := url.Values{"status": {"active"}, "limit": {"200"}}
		if cursor != "" {
			v.Set("cursor", cursor)
		}
		var body struct {
			Data []seriesRow `json:"data"`
			Page struct {
				HasMore    bool    `json:"has_more"`
				NextCursor *string `json:"next_cursor"`
			} `json:"page"`
		}
		if err := f.getJSON(ctx, "recurring-invoices", v, &body); err != nil {
			return nil, wrap("recurring-invoices", err)
		}
		rows = append(rows, body.Data...)
		if !body.Page.HasMore || body.Page.NextCursor == nil {
			return rows, nil
		}
		cursor = *body.Page.NextCursor
	}
}
