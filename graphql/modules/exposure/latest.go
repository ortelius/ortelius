package exposure

import "time"

// Latest is the most recent published release (or the most recently deployed
// release) of one project, together with the vulnerability links of that
// release. Since is the moment that counts from: the release's publication
// date, or the time it was last deployed.
type Latest struct {
	Project      string
	Version      string
	Since        time.Time
	Associations []Association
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
	for i := range items {
		if items[i].Since.IsZero() {
			continue
		}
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
		}
	}
	return len(counted)
}
