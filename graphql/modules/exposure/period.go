package exposure

import (
	"fmt"
	"time"
)

// Params are the validated report filters.
type Params struct {
	Period              string // "30d", "90d", "6m", "12m" or "custom"
	Start, End          string // custom range, YYYY-MM-DD or RFC3339
	Project             string // exact release name, e.g. "owner/repo"
	Org                 string // software collection = Ortelius org
	Ecosystem           string // purl type, e.g. "npm"
	Severities          []string
	Mine                bool   // true = "My Software", false = all monitored public software
	Dependency          string // "all", "direct" or "transitive"
	IncludeAssociations bool
	Username            string
}

// ResolvePeriod converts the period selector into concrete dates.
func ResolvePeriod(p Params, now time.Time) (start, end time.Time, err error) {
	end = now
	switch p.Period {
	case "24h":
		start = now.Add(-24 * time.Hour)
	case "7d":
		start = now.AddDate(0, 0, -7)
	case "14d":
		start = now.AddDate(0, 0, -14)
	case "30d":
		start = now.AddDate(0, 0, -30)
	case "90d":
		start = now.AddDate(0, 0, -90)
	case "6m":
		start = now.AddDate(0, -6, 0)
	case "12m", "":
		start = now.AddDate(-1, 0, 0)
	case "custom":
		if start, err = parseDate(p.Start, false); err != nil {
			return start, end, fmt.Errorf("invalid start date: %w", err)
		}
		if end, err = parseDate(p.End, true); err != nil {
			return start, end, fmt.Errorf("invalid end date: %w", err)
		}
		if end.After(now) {
			end = now
		}
		if !start.Before(end) {
			return start, end, fmt.Errorf("start date must be before end date")
		}
	default:
		return start, end, fmt.Errorf("unknown period %q", p.Period)
	}
	return start, end, nil
}

func parseDate(s string, endOfDay bool) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return t, err
	}
	if endOfDay {
		t = t.Add(24*time.Hour - time.Second)
	}
	return t.UTC(), nil
}

func parseTS(s *string) time.Time {
	if s == nil || *s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05.000Z", "2006-01-02"} {
		if t, err := time.Parse(layout, *s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}