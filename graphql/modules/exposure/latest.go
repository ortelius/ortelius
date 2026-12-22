package exposure

import (
	"sort"
	"time"
)

// Latest is the most recent published release (or the most recently deployed
// release) of one project, together with the vulnerability links of that
// release. Since is the moment that counts from: the release's publication
// date, or the time it was last deployed.
type Latest struct {
	Org          string
	Project      string
	Endpoint     string // endpoint of the latest deployment; empty for releases
	Version      string
	Since        time.Time
	Associations []Association
}

// ProjectCount is one project's share of a "since the latest ..." figure.
type ProjectCount struct {
	Org      string `json:"org"`
	Project  string `json:"project"`
	Version  string `json:"version"`
	Endpoint string `json:"endpoint,omitempty"`
	Count    int    `json:"count"`
}

// CountSince returns the number of unique vulnerabilities disclosed after
// each project's Since moment (and not in the future) that affect that
// project's latest release.
//
// The same rules as the rest of the report apply: ids that are aliases of one
// another (GHSA / PYSEC / CVE) count once, the earliest known disclosure date
// wins, the highest known severity wins, a vulnerability with no known
// disclosure date is not counted (it cannot be shown to be newer than the
// release), and the severity filter, when given, keeps only those severities.
func CountSince(items []Latest, severities []string, known map[string]time.Time, now time.Time) int {
	total, _ := CountByProject(items, severities, known, now)
	return total
}

// CountByProject returns the CountSince total together with the projects that
// contribute to it, highest count first. A vulnerability that affects several
// projects counts once in the total and once in each of those projects, so the
// per-project counts can add up to more than the total.
func CountByProject(items []Latest, severities []string, known map[string]time.Time, now time.Time) (int, []ProjectCount) {
	sevFilter := map[string]bool{}
	for _, s := range severities {
		sevFilter[NormalizeSeverity(s)] = true
	}

	disclosed := map[string]time.Time{}
	severity := map[string]string{}
	for i := range items {
		for _, a := range items[i].Associations {
			cid := CanonicalID(a.ID, a.Aliases)
			d := earliest(disclosed[cid], a.DisclosedAt)
			d = earliest(d, known[a.ID])
			for _, al := range a.Aliases {
				d = earliest(d, known[al])
			}
			disclosed[cid] = d
			if s := NormalizeSeverity(a.Severity); severity[cid] == "" || sevRank(s) > sevRank(severity[cid]) {
				severity[cid] = s
			}
		}
	}

	counted := map[string]bool{}
	projects := []ProjectCount{}
	for i := range items {
		if items[i].Since.IsZero() {
			continue
		}
		own := map[string]bool{}
		for _, a := range items[i].Associations {
			cid := CanonicalID(a.ID, a.Aliases)
			d := disclosed[cid]
			if d.IsZero() || !d.After(items[i].Since) || d.After(now) {
				continue
			}
			if len(sevFilter) > 0 && !sevFilter[severity[cid]] {
				continue
			}
			counted[cid] = true
			own[cid] = true
		}
		if len(own) > 0 {
			projects = append(projects, ProjectCount{
				Org: items[i].Org, Project: items[i].Project, Version: items[i].Version,
				Endpoint: items[i].Endpoint, Count: len(own),
			})
		}
	}
	sort.Slice(projects, func(i, j int) bool {
		a, b := projects[i], projects[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.Project != b.Project {
			return a.Project < b.Project
		}
		return a.Org < b.Org
	})
	return len(counted), projects
}