package exposure

import (
	"testing"
	"time"
)

func TestCountSince(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	since := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	after := since.AddDate(0, 1, 0)
	before := since.AddDate(0, -1, 0)

	items := []Latest{
		{Project: "a", Since: since, Associations: []Association{
			{ID: "CVE-1", DisclosedAt: after, Severity: "HIGH"},
			{ID: "GHSA-1", Aliases: []string{"CVE-1"}, DisclosedAt: after, Severity: "CRITICAL"}, // same vulnerability
			{ID: "CVE-2", DisclosedAt: before, Severity: "LOW"},                                  // older than the release
			{ID: "CVE-3", Severity: "LOW"},                                                       // no disclosure date
			{ID: "CVE-4", DisclosedAt: now.AddDate(0, 0, 3), Severity: "LOW"},                    // in the future
		}},
		{Project: "b", Since: since, Associations: []Association{
			{ID: "CVE-1", DisclosedAt: after, Severity: "HIGH"}, // shared with project a: counted once
			{ID: "CVE-5", DisclosedAt: after, Severity: "MEDIUM"},
		}},
	}
	if got := CountSince(items, nil, nil, now); got != 2 {
		t.Fatalf("unique count = %d, want 2", got)
	}
	// CVE-1 is CRITICAL (highest across its ids), CVE-5 is MEDIUM.
	if got := CountSince(items, []string{"critical"}, nil, now); got != 1 {
		t.Fatalf("critical count = %d, want 1", got)
	}
	// An alias with an earlier known disclosure date means the CVE predates the release.
	known := map[string]time.Time{"CVE-5": before}
	if got := CountSince(items, nil, known, now); got != 1 {
		t.Fatalf("with earlier alias date = %d, want 1", got)
	}
	// A known date can also supply a missing one.
	if got := CountSince(items, nil, map[string]time.Time{"CVE-3": after}, now); got != 3 {
		t.Fatalf("with supplied date = %d, want 3", got)
	}
	if got := CountSince(nil, nil, nil, now); got != 0 {
		t.Fatalf("empty = %d, want 0", got)
	}
	if got := CountSince([]Latest{{Project: "z", Associations: items[0].Associations}}, nil, nil, now); got != 0 {
		t.Fatalf("zero Since must count nothing, got %d", got)
	}
}

func TestCountByProject(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	since := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	after := since.AddDate(0, 1, 0)
	cve := func(id string) Association { return Association{ID: id, DisclosedAt: after, Severity: "HIGH"} }

	total, got := CountByProject([]Latest{
		{Org: "o", Project: "a", Version: "1", Since: since, Associations: []Association{cve("CVE-1")}},
		{Org: "o", Project: "b", Version: "2", Endpoint: "prod", Since: since, Associations: []Association{cve("CVE-1"), cve("CVE-2")}},
		{Org: "o", Project: "clean", Version: "3", Since: since},
	}, nil, nil, now)

	if total != 2 {
		t.Fatalf("total = %d, want 2", total)
	}
	want := []ProjectCount{
		{Org: "o", Project: "b", Version: "2", Endpoint: "prod", Count: 2},
		{Org: "o", Project: "a", Version: "1", Count: 1},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("breakdown = %+v, want %+v", got, want)
	}
}