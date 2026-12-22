// Package exposure implements the Post-Release Vulnerability Exposure report.
//
// The report measures how often vulnerabilities that were disclosed AFTER a
// software release was published later turn out to affect that release, even
// though the release itself never changed.
//
// This file is deliberately free of database and GraphQL imports. The resolver
// (resolvers.go) turns database rows into []Release; Compute turns those into a
// Report. Keeping the statistics pure makes every calculation unit-testable.
//
// Two lenses are used and labelled in the Methodology section of the report:
//
//   - Disclosure lens: "which vulnerabilities were disclosed during the
//     reporting period and hit software that was already published?" Used for
//     counts, rates, the weekly/monthly chart and the project table.
//   - Publication-cohort lens: "of the releases published during the reporting
//     period, how long until each was first hit?" Used for time-to-first-CVE,
//     the exposure curve and the 30/60/90/180/365-day percentages. Releases
//     that have not been observed for a full interval are handled with a
//     Kaplan-Meier estimate (curve) or excluded from that interval's
//     denominator (eligible-release percentages), never counted as unaffected.
package exposure

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Severity labels. UNKNOWN means no severity data exists for the CVE; it is not
// the same as LOW (the ingestion pipeline stores LOW for missing CVSS data, so
// the resolver detects missing severity itself and passes UNKNOWN).
const (
	SevCritical = "CRITICAL"
	SevHigh     = "HIGH"
	SevMedium   = "MEDIUM"
	SevLow      = "LOW"
	SevUnknown  = "UNKNOWN"
)

// Scope of the package that carries a vulnerability inside a release's SBOM.
const (
	ScopeDirect     = "direct"
	ScopeTransitive = "transitive"
)

// CurveDays are the x-axis intervals of the exposure curve.
var CurveDays = []int{0, 7, 14, 30, 60, 90, 180, 365}

// WindowDays are the intervals reported as "percentage of eligible releases
// impacted within N days".
var WindowDays = []int{30, 60, 90, 180, 365}

// DefaultMinSample is the smallest number of releases at risk for which a
// percentage is reported rather than flagged as insufficient data.
const DefaultMinSample = 10

const hoursPerDay = 24.0
const daysPerMonth = 30.4375

// Association is one release -> vulnerability-document link (one release2cve
// edge). A release can have several for the same CVE: different OSV documents
// (GHSA-..., PYSEC-..., the CVE itself) or different packages.
type Association struct {
	ID          string    // OSV document id, e.g. "GHSA-xxxx" or "CVE-2024-1"
	Aliases     []string  // OSV aliases of that document
	DisclosedAt time.Time // original publication of the document; zero when unknown
	Severity    string    // CRITICAL/HIGH/MEDIUM/LOW or UNKNOWN
	Package     string    // base purl of the affected package
	Scope       string    // ScopeDirect, ScopeTransitive or "" when no evidence
	FixedAt     time.Time // date an upstream fix became available; zero when unknown
}

// Release is one published release of a monitored project.
type Release struct {
	Project      string
	Version      string
	Ecosystem    string    // e.g. "npm"; "" when unknown
	PublishedAt  time.Time // zero when missing or implausible
	HasSBOM      bool
	Associations []Association
}

// Options control a Compute call.
type Options struct {
	Now         time.Time
	PeriodStart time.Time
	PeriodEnd   time.Time
	// Severities restricts which severities count. Empty means all.
	Severities []string
	// KnownDisclosure maps an OSV id to its publication time. It lets an alias
	// that is not linked to a release (for example the CVE record behind a
	// GHSA advisory) still contribute its earlier disclosure date.
	KnownDisclosure map[string]time.Time
	// MinSample is the smallest at-risk count that is reported. Default 10.
	MinSample int
	// IncludeAssociations adds one row per (release, CVE) for CSV export.
	IncludeAssociations bool
}

// ---------------------------------------------------------------------------
// Report types (JSON field names are the API contract).
// ---------------------------------------------------------------------------

// Report is the complete result returned to the UI and used by exports.
type Report struct {
	Summary      Summary         `json:"summary"`
	Curve        []CurveSeries   `json:"curve"`
	Disclosures  Disclosures     `json:"disclosures"`
	TimeToFirst  TimeToFirst     `json:"time_to_first"`
	Projects     []ProjectRow    `json:"projects"`
	Rates        Rates           `json:"rates"`
	Findings     []Finding       `json:"findings"`
	DataQuality  DataQuality     `json:"data_quality"`
	Methodology  Methodology     `json:"methodology"`
	Cohort       CohortInfo      `json:"cohort"`
	Associations []ExportRowLite `json:"associations,omitempty"`
}

// Summary holds the executive summary cards. A nil pointer means N/A.
type Summary struct {
	ProjectsMonitored    int      `json:"projects_monitored"`
	ReleasesAnalyzed     int      `json:"releases_analyzed"`
	ReleasesImpacted     int      `json:"releases_impacted"`
	ReleasesImpactedPct  *float64 `json:"releases_impacted_pct"`
	MedianDaysToFirstCVE *float64 `json:"median_days_to_first_cve"`
	NewPostReleaseCVEs   int      `json:"new_post_release_cves"`
	HighCriticalCVEs     int      `json:"high_critical_cves"`
	// AvgHoursBetweenCVEs: reporting-window hours divided by unique CVEs.
	AvgHoursBetweenCVEs *float64 `json:"avg_hours_between_cves"`
	DependencyExposure  *float64 `json:"dependency_exposure_pct"`
	// DependencyEvidence is how many unique CVEs had scope evidence.
	DependencyEvidence int `json:"dependency_evidence_count"`

	// Filled in by the resolver (see latest_db.go), not by Compute. They count
	// from each project's latest published release / latest deployment up to
	// now, so the reporting period does not apply to them.
	CVEsSinceLastRelease   int  `json:"cves_since_last_release"`
	LastReleaseProjects    int  `json:"last_release_projects"`
	CVEsSinceLastDeploy    *int `json:"cves_since_last_deployment"` // nil: no deployment data
	LastDeploymentProjects int  `json:"last_deployment_projects"`
	// The projects behind the two counts above.
	ReleaseBreakdown    []ProjectCount `json:"last_release_breakdown"`
	DeploymentBreakdown []ProjectCount `json:"last_deployment_breakdown"`
}

// CurvePoint is one x position on an exposure curve.
type CurvePoint struct {
	Days int `json:"days"`
	// Pct is the Kaplan-Meier cumulative percentage of releases impacted by
	// Days after publication. Nil when fewer than MinSample releases are still
	// under observation at Days (insufficient data).
	Pct *float64 `json:"pct"`
	// EligiblePct is the plain share among releases observed for at least Days.
	EligiblePct *float64 `json:"eligible_pct"`
	AtRisk      int      `json:"at_risk"`  // releases observed for at least Days
	Impacted    int      `json:"impacted"` // of those, hit within Days
}

// CurveSeries is the curve for one severity selection.
type CurveSeries struct {
	Severity string       `json:"severity"` // ALL, CRITICAL, HIGH, MEDIUM, LOW, UNKNOWN, HIGH_CRITICAL
	Points   []CurvePoint `json:"points"`
}

// SeverityCounts counts unique CVEs by severity.
type SeverityCounts struct {
	Critical int `json:"critical"`
	High     int `json:"high"`
	Medium   int `json:"medium"`
	Low      int `json:"low"`
	Unknown  int `json:"unknown"`
}

// Total returns the sum across severities.
func (s SeverityCounts) Total() int { return s.Critical + s.High + s.Medium + s.Low + s.Unknown }

func (s *SeverityCounts) add(sev string) {
	switch sev {
	case SevCritical:
		s.Critical++
	case SevHigh:
		s.High++
	case SevMedium:
		s.Medium++
	case SevLow:
		s.Low++
	default:
		s.Unknown++
	}
}

// Bucket is one week or month of newly disclosed CVEs.
type Bucket struct {
	Start string `json:"start"` // YYYY-MM-DD
	SeverityCounts
}

// Disclosures backs the stacked bar chart.
type Disclosures struct {
	Weekly  []Bucket `json:"weekly"`
	Monthly []Bucket `json:"monthly"`
}

// TimeBand is one bar of the time-to-first-vulnerability distribution.
type TimeBand struct {
	Label    string `json:"label"`
	Releases int    `json:"releases"`
}

// TimeToFirst backs the distribution chart.
type TimeToFirst struct {
	Bands []TimeBand `json:"bands"`
	// Observation period (days since publication) of the releases that had no
	// newly disclosed CVE, so readers do not mistake "none yet" for "safe".
	NoCVEMinObservedDays    *float64 `json:"no_cve_min_observed_days"`
	NoCVEMedianObservedDays *float64 `json:"no_cve_median_observed_days"`
	NoCVEMaxObservedDays    *float64 `json:"no_cve_max_observed_days"`
	CohortReleases          int      `json:"cohort_releases"`
}

// ProjectRow is one row of the project comparison table.
type ProjectRow struct {
	Project              string   `json:"project"`
	Ecosystem            string   `json:"ecosystem"`
	ReleasesAnalyzed     int      `json:"releases_analyzed"`
	ReleasesImpacted     int      `json:"releases_impacted"`
	ReleasesImpactedPct  *float64 `json:"releases_impacted_pct"`
	MedianDaysToFirstCVE *float64 `json:"median_days_to_first_cve"`
	UniqueCVEs           int      `json:"unique_cves"`
	CriticalCVEs         int      `json:"critical_cves"`
	HighCVEs             int      `json:"high_cves"`
	MedianDaysToFix      *float64 `json:"median_days_to_fix"`
	LatestDisclosure     string   `json:"latest_disclosure"` // RFC3339 or ""
}

// WindowPct is "percentage of eligible releases impacted within N days".
type WindowPct struct {
	Days     int      `json:"days"`
	Pct      *float64 `json:"pct"`
	Eligible int      `json:"eligible"`
	Impacted int      `json:"impacted"`
}

// Rates are the additional research statistics (section 7).
type Rates struct {
	AvgDailyNewCVEs          *float64    `json:"avg_daily_new_cves"`
	AvgWeeklyNewCVEs         *float64    `json:"avg_weekly_new_cves"`
	NewCVEsPer100ReleaseMths *float64    `json:"new_cves_per_100_release_months"`
	ReleaseMonths            float64     `json:"release_months"`
	Associations             int         `json:"release_cve_associations"`
	WithinDays               []WindowPct `json:"within_days"`
	ProjectsImpactedPct      *float64    `json:"projects_impacted_pct"`
	DependencyPct            *float64    `json:"dependency_pct"`
	MedianDaysToUpstreamFix  *float64    `json:"median_days_to_upstream_fix"`
	CVEsWithFixDate          int         `json:"cves_with_fix_date"`
}

// Finding is one generated, data-backed statement.
type Finding struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// DataQuality identifies missing or incomplete inputs.
type DataQuality struct {
	ReleasesInScope            int `json:"releases_in_scope"`
	MissingPublicationDate     int `json:"missing_publication_date"`
	MissingSBOM                int `json:"missing_sbom"`
	EligibleReleases           int `json:"eligible_releases"`
	AssociationsMissingDate    int `json:"associations_missing_disclosure_date"`
	CVEsUnknownSeverity        int `json:"cves_unknown_severity"`
	CVEsWithScopeEvidence      int `json:"cves_with_scope_evidence"`
	CVEsWithoutScopeEvidence   int `json:"cves_without_scope_evidence"`
	CVEsWithFixDate            int `json:"cves_with_fix_date"`
	ReleasesWithoutEcosystem   int `json:"releases_without_ecosystem"`
	CohortWithShortObservation int `json:"cohort_releases_observed_under_30_days"`
}

// Methodology documents how the numbers were produced; it is shown in the UI
// and included in every export.
type Methodology struct {
	PeriodStart     string   `json:"period_start"`
	PeriodEnd       string   `json:"period_end"`
	ObservationEnd  string   `json:"observation_end"`
	GeneratedAt     string   `json:"generated_at"`
	SampleReleases  int      `json:"sample_releases"`
	SampleProjects  int      `json:"sample_projects"`
	SampleCVEs      int      `json:"sample_cves"`
	DataSources     []string `json:"data_sources"`
	Calculations    []string `json:"calculations"`
	Limitations     []string `json:"limitations"`
	SeverityFilter  []string `json:"severity_filter"`
	MinSample       int      `json:"min_sample"`
	WindowDaysTotal float64  `json:"window_days"`
}

// CohortInfo describes the publication cohort.
type CohortInfo struct {
	Releases int `json:"releases"`
	Impacted int `json:"impacted"`
}

// ExportRowLite is one release-CVE association used for CSV export.
type ExportRowLite struct {
	Project         string `json:"project"`
	Version         string `json:"version"`
	Ecosystem       string `json:"ecosystem"`
	PublishedAt     string `json:"published_at"`
	CVE             string `json:"cve"`
	Severity        string `json:"severity"`
	DisclosedAt     string `json:"disclosed_at"`
	DaysAfterPublic string `json:"days_after_publication"`
	Package         string `json:"package"`
	Scope           string `json:"scope"`
}

// ---------------------------------------------------------------------------
// Helpers.
// ---------------------------------------------------------------------------

func f64(v float64) *float64 { return &v }

func pct(num, den int) *float64 {
	if den <= 0 {
		return nil
	}
	return f64(round1(float64(num) * 100 / float64(den)))
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

func median(vals []float64) *float64 {
	if len(vals) == 0 {
		return nil
	}
	s := append([]float64(nil), vals...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return f64(round1(s[n/2]))
	}
	return f64(round1((s[n/2-1] + s[n/2]) / 2))
}

func days(from, to time.Time) float64 { return to.Sub(from).Hours() / hoursPerDay }

// NormalizeSeverity maps arbitrary input to one of the severity constants.
func NormalizeSeverity(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case SevCritical:
		return SevCritical
	case SevHigh:
		return SevHigh
	case SevMedium, "MODERATE":
		return SevMedium
	case SevLow:
		return SevLow
	default:
		return SevUnknown
	}
}

func sevRank(s string) int {
	switch s {
	case SevCritical:
		return 4
	case SevHigh:
		return 3
	case SevMedium:
		return 2
	case SevLow:
		return 1
	default:
		return 0
	}
}

// CanonicalID collapses the ids one vulnerability is published under (OSV
// GHSA-/PYSEC-/GO- records, the CVE record, ...) to a single identifier: the
// CVE id when any of the id/aliases is one, otherwise the document id itself.
func CanonicalID(id string, aliases []string) string {
	if strings.HasPrefix(strings.ToUpper(id), "CVE-") {
		return strings.ToUpper(id)
	}
	var cves []string
	for _, a := range aliases {
		if strings.HasPrefix(strings.ToUpper(a), "CVE-") {
			cves = append(cves, strings.ToUpper(a))
		}
	}
	if len(cves) > 0 {
		sort.Strings(cves)
		return cves[0]
	}
	return id
}

type cveInfo struct {
	id         string
	disclosed  time.Time
	severity   string
	fixedAt    time.Time
	scopeKnown bool
	transitive bool
}

type relEvent struct {
	cve   *cveInfo
	scope string
	pkgs  map[string]bool
}

type relState struct {
	rel       *Release
	events    map[string]*relEvent // canonical id -> event (post-release, in observation)
	firstSecs map[string]float64   // series -> first event delta in days
}

func earliest(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero():
		return a
	case b.Before(a):
		return b
	}
	return a
}

func isoWeekStart(t time.Time) time.Time {
	t = t.UTC()
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	off := (int(d.Weekday()) + 6) % 7 // Monday = 0
	return d.AddDate(0, 0, -off)
}

func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func fmtDate(t time.Time) string { return t.UTC().Format("2006-01-02") }

// ---------------------------------------------------------------------------
// Compute.
// ---------------------------------------------------------------------------

// Compute builds the full report from the monitored releases.
func Compute(releases []Release, opt Options) Report {
	if opt.Now.IsZero() {
		opt.Now = time.Now().UTC()
	}
	if opt.MinSample <= 0 {
		opt.MinSample = DefaultMinSample
	}
	if opt.PeriodEnd.IsZero() || opt.PeriodEnd.After(opt.Now) {
		opt.PeriodEnd = opt.Now
	}
	if opt.PeriodStart.IsZero() {
		opt.PeriodStart = opt.PeriodEnd.AddDate(-1, 0, 0)
	}
	obsEnd := opt.PeriodEnd // observation ends at the end of the period (never in the future)
	windowDays := math.Max(days(opt.PeriodStart, obsEnd), 0)

	sevFilter := map[string]bool{}
	for _, s := range opt.Severities {
		sevFilter[NormalizeSeverity(s)] = true
	}
	sevAllowed := func(s string) bool { return len(sevFilter) == 0 || sevFilter[s] }

	dq := DataQuality{ReleasesInScope: len(releases)}

	// ---- Step A: report-wide identity of every vulnerability -----------------
	// One canonical CVE has one disclosure date (earliest known across every
	// alias) and one severity (highest known), regardless of which release or
	// document it was reached through.
	global := map[string]*cveInfo{}
	for i := range releases {
		for _, a := range releases[i].Associations {
			cid := CanonicalID(a.ID, a.Aliases)
			ci := global[cid]
			if ci == nil {
				ci = &cveInfo{id: cid}
				global[cid] = ci
			}
			ci.disclosed = earliest(ci.disclosed, a.DisclosedAt)
			ci.disclosed = earliest(ci.disclosed, opt.KnownDisclosure[a.ID])
			for _, al := range a.Aliases {
				ci.disclosed = earliest(ci.disclosed, opt.KnownDisclosure[al])
			}
			if s := NormalizeSeverity(a.Severity); sevRank(s) > sevRank(ci.severity) || ci.severity == "" {
				ci.severity = s
			}
			ci.fixedAt = earliest(ci.fixedAt, a.FixedAt)
		}
	}

	// ---- Step B: eligible releases and their post-release events -------------
	var states []*relState
	projectEco := map[string]map[string]int{}
	for i := range releases {
		r := &releases[i]
		if r.PublishedAt.IsZero() || r.PublishedAt.After(opt.Now) {
			dq.MissingPublicationDate++
			continue
		}
		if !r.HasSBOM {
			dq.MissingSBOM++
			continue
		}
		if r.PublishedAt.After(obsEnd) {
			continue // not yet published at the end of the observation period
		}
		dq.EligibleReleases++
		if r.Ecosystem == "" {
			dq.ReleasesWithoutEcosystem++
		} else {
			if projectEco[r.Project] == nil {
				projectEco[r.Project] = map[string]int{}
			}
			projectEco[r.Project][r.Ecosystem]++
		}

		st := &relState{rel: r, events: map[string]*relEvent{}, firstSecs: map[string]float64{}}
		for _, a := range r.Associations {
			cid := CanonicalID(a.ID, a.Aliases)
			ci := global[cid]
			if ci.disclosed.IsZero() {
				dq.AssociationsMissingDate++
				continue
			}
			// Only vulnerabilities disclosed strictly after publication, and
			// within the observation period, are post-release vulnerabilities.
			if !ci.disclosed.After(r.PublishedAt) || ci.disclosed.After(obsEnd) {
				continue
			}
			if !sevAllowed(ci.severity) {
				continue
			}
			ev := st.events[cid]
			if ev == nil {
				ev = &relEvent{cve: ci, pkgs: map[string]bool{}}
				st.events[cid] = ev
			}
			if a.Package != "" {
				ev.pkgs[a.Package] = true
			}
			// A CVE reached through any direct dependency is direct.
			if a.Scope == ScopeDirect || (a.Scope == ScopeTransitive && ev.scope != ScopeDirect) {
				ev.scope = a.Scope
			}
		}
		states = append(states, st)
	}

	// Per-release first-event times per severity series.
	for _, st := range states {
		for _, ev := range st.events {
			d := days(st.rel.PublishedAt, ev.cve.disclosed)
			upd := func(key string) {
				if cur, ok := st.firstSecs[key]; !ok || d < cur {
					st.firstSecs[key] = d
				}
			}
			upd("ALL")
			upd(ev.cve.severity)
			if ev.cve.severity == SevCritical || ev.cve.severity == SevHigh {
				upd("HIGH_CRITICAL")
			}
		}
	}

	// ---- Disclosure lens ------------------------------------------------------
	winCVEs := map[string]*cveInfo{}    // unique CVEs disclosed in the window
	winAssoc := 0                       // unique (release, CVE) pairs in the window
	releaseMonths := 0.0                // exposure time inside the window
	projectsAll := map[string]bool{}    // projects analysed
	projectsHit := map[string]bool{}    // projects with >=1 window CVE
	impactedReleases := 0               // releases with >=1 window CVE
	scopeKnown, scopeTransitive := 0, 0 // unique CVEs with scope evidence
	scopeByCVE := map[string]string{}   // CVE -> merged scope
	type projAgg struct {
		releases, impacted int
		cves               map[string]*cveInfo
		firstDays          []float64
		latest             time.Time
		fixDays            []float64
	}
	projects := map[string]*projAgg{}
	var export []ExportRowLite

	for _, st := range states {
		r := st.rel
		projectsAll[r.Project] = true
		pa := projects[r.Project]
		if pa == nil {
			pa = &projAgg{cves: map[string]*cveInfo{}}
			projects[r.Project] = pa
		}
		pa.releases++

		// Exposure months inside the window.
		from := r.PublishedAt
		if from.Before(opt.PeriodStart) {
			from = opt.PeriodStart
		}
		if obsEnd.After(from) {
			releaseMonths += days(from, obsEnd) / daysPerMonth
		}

		hit := false
		minFirst := math.MaxFloat64
		for cid, ev := range st.events {
			d := days(r.PublishedAt, ev.cve.disclosed)
			if d < minFirst {
				minFirst = d
			}
			if opt.IncludeAssociations {
				export = append(export, ExportRowLite{
					Project: r.Project, Version: r.Version, Ecosystem: r.Ecosystem,
					PublishedAt: r.PublishedAt.UTC().Format(time.RFC3339), CVE: cid,
					Severity: ev.cve.severity, DisclosedAt: ev.cve.disclosed.UTC().Format(time.RFC3339),
					DaysAfterPublic: fmt.Sprintf("%.1f", d), Package: joinKeys(ev.pkgs), Scope: ev.scope,
				})
			}
			if ev.cve.disclosed.Before(opt.PeriodStart) {
				continue // outside the disclosure window
			}
			hit = true
			winAssoc++
			winCVEs[cid] = ev.cve
			pa.cves[cid] = ev.cve
			if ev.cve.disclosed.After(pa.latest) {
				pa.latest = ev.cve.disclosed
			}
			if ev.scope == ScopeDirect || (ev.scope == ScopeTransitive && scopeByCVE[cid] != ScopeDirect) {
				scopeByCVE[cid] = ev.scope
			}
		}
		if hit {
			impactedReleases++
			projectsHit[r.Project] = true
			pa.impacted++
			pa.firstDays = append(pa.firstDays, minFirst)
		}
	}
	for _, sc := range scopeByCVE {
		scopeKnown++
		if sc == ScopeTransitive {
			scopeTransitive++
		}
	}

	var sevCounts SeverityCounts
	hc := 0
	var fixDays []float64
	for _, ci := range winCVEs {
		sevCounts.add(ci.severity)
		if ci.severity == SevCritical || ci.severity == SevHigh {
			hc++
		}
		if ci.severity == SevUnknown {
			dq.CVEsUnknownSeverity++
		}
		if !ci.fixedAt.IsZero() && !ci.fixedAt.Before(ci.disclosed) {
			fixDays = append(fixDays, days(ci.disclosed, ci.fixedAt))
			dq.CVEsWithFixDate++
		}
	}
	dq.CVEsWithScopeEvidence = scopeKnown
	dq.CVEsWithoutScopeEvidence = len(winCVEs) - scopeKnown

	// ---- Publication-cohort lens ---------------------------------------------
	var cohort []*relState
	for _, st := range states {
		if !st.rel.PublishedAt.Before(opt.PeriodStart) {
			cohort = append(cohort, st)
		}
	}
	var firstAll []float64
	cohortImpacted := 0
	for _, st := range cohort {
		if d, ok := st.firstSecs["ALL"]; ok {
			firstAll = append(firstAll, d)
			cohortImpacted++
		}
		if days(st.rel.PublishedAt, obsEnd) < 30 {
			dq.CohortWithShortObservation++
		}
	}

	// ---- Assemble -------------------------------------------------------------
	rep := Report{}
	rep.Summary = Summary{
		ProjectsMonitored:   len(projectsAll),
		ReleasesAnalyzed:    len(states),
		ReleasesImpacted:    impactedReleases,
		ReleasesImpactedPct: pct(impactedReleases, len(states)),
		NewPostReleaseCVEs:  len(winCVEs),
		HighCriticalCVEs:    hc,
		DependencyEvidence:  scopeKnown,
	}
	if len(states) == 0 {
		rep.Summary.ReleasesImpactedPct = nil
	}
	if len(cohort) > 0 && len(firstAll) > 0 {
		rep.Summary.MedianDaysToFirstCVE = median(firstAll)
	}
	if len(winCVEs) > 0 && windowDays > 0 {
		rep.Summary.AvgHoursBetweenCVEs = f64(round1(windowDays * hoursPerDay / float64(len(winCVEs))))
	}
	if scopeKnown > 0 {
		rep.Summary.DependencyExposure = pct(scopeTransitive, scopeKnown)
	}

	rep.Curve = buildCurves(cohort, obsEnd, opt.MinSample)
	rep.Disclosures = buildBuckets(winCVEs, opt.PeriodStart, obsEnd)
	rep.TimeToFirst = buildTimeToFirst(cohort, obsEnd)
	rep.Cohort = CohortInfo{Releases: len(cohort), Impacted: cohortImpacted}

	// Project table.
	names := make([]string, 0, len(projects))
	for n := range projects {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		pa := projects[n]
		row := ProjectRow{
			Project: n, Ecosystem: dominant(projectEco[n]),
			ReleasesAnalyzed: pa.releases, ReleasesImpacted: pa.impacted,
			ReleasesImpactedPct:  pct(pa.impacted, pa.releases),
			MedianDaysToFirstCVE: median(pa.firstDays),
			UniqueCVEs:           len(pa.cves),
		}
		var pf []float64
		for _, ci := range pa.cves {
			switch ci.severity {
			case SevCritical:
				row.CriticalCVEs++
			case SevHigh:
				row.HighCVEs++
			}
			if !ci.fixedAt.IsZero() && !ci.fixedAt.Before(ci.disclosed) {
				pf = append(pf, days(ci.disclosed, ci.fixedAt))
			}
		}
		row.MedianDaysToFix = median(pf)
		if !pa.latest.IsZero() {
			row.LatestDisclosure = pa.latest.UTC().Format(time.RFC3339)
		}
		rep.Projects = append(rep.Projects, row)
	}

	// Rates.
	rates := Rates{ReleaseMonths: round1(releaseMonths), Associations: winAssoc}
	if windowDays > 0 {
		rates.AvgDailyNewCVEs = f64(math.Round(float64(len(winCVEs))/windowDays*100) / 100)
		rates.AvgWeeklyNewCVEs = f64(math.Round(float64(len(winCVEs))/windowDays*7*100) / 100)
	}
	if releaseMonths > 0 {
		rates.NewCVEsPer100ReleaseMths = f64(math.Round(float64(winAssoc)/releaseMonths*100*10) / 10)
	}
	for _, w := range WindowDays {
		wp := WindowPct{Days: w}
		for _, st := range cohort {
			if days(st.rel.PublishedAt, obsEnd) < float64(w) {
				continue // not yet observed for a full interval
			}
			wp.Eligible++
			if d, ok := st.firstSecs["ALL"]; ok && d <= float64(w) {
				wp.Impacted++
			}
		}
		if wp.Eligible >= opt.MinSample {
			wp.Pct = pct(wp.Impacted, wp.Eligible)
		}
		rates.WithinDays = append(rates.WithinDays, wp)
	}
	rates.ProjectsImpactedPct = pct(len(projectsHit), len(projectsAll))
	rates.DependencyPct = rep.Summary.DependencyExposure
	rates.MedianDaysToUpstreamFix = median(fixDays)
	rates.CVEsWithFixDate = len(fixDays)
	rep.Rates = rates

	rep.DataQuality = dq
	rep.Methodology = buildMethodology(opt, obsEnd, windowDays, rep, len(winCVEs))
	rep.Findings = buildFindings(rep, opt.MinSample)
	rep.Associations = export
	return rep
}

func joinKeys(m map[string]bool) string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ";")
}

func dominant(m map[string]int) string {
	best, bc := "", 0
	for k, c := range m {
		if c > bc || (c == bc && k < best) {
			best, bc = k, c
		}
	}
	return best
}

// ---------------------------------------------------------------------------
// Exposure curve (Kaplan-Meier).
// ---------------------------------------------------------------------------

var curveSeriesKeys = []string{"ALL", "HIGH_CRITICAL", SevCritical, SevHigh, SevMedium, SevLow, SevUnknown}

type surv struct {
	t     float64
	event bool
}

func buildCurves(cohort []*relState, obsEnd time.Time, minSample int) []CurveSeries {
	var out []CurveSeries
	for _, key := range curveSeriesKeys {
		obs := make([]surv, 0, len(cohort))
		for _, st := range cohort {
			follow := days(st.rel.PublishedAt, obsEnd)
			if d, ok := st.firstSecs[key]; ok {
				obs = append(obs, surv{t: d, event: true})
			} else {
				obs = append(obs, surv{t: follow, event: false})
			}
		}
		out = append(out, CurveSeries{Severity: key, Points: kmPoints(obs, cohort, key, obsEnd, minSample)})
	}
	return out
}

// kmPoints evaluates the Kaplan-Meier cumulative incidence 1-S(t) at CurveDays.
// Releases not yet observed for t days are right-censored at their observed
// age, so they neither count as impacted nor as safe at later intervals.
func kmPoints(obs []surv, cohort []*relState, key string, obsEnd time.Time, minSample int) []CurvePoint {
	sort.Slice(obs, func(i, j int) bool {
		if obs[i].t != obs[j].t {
			return obs[i].t < obs[j].t
		}
		return obs[i].event && !obs[j].event // events before censoring at ties
	})
	n := len(obs)
	pts := make([]CurvePoint, 0, len(CurveDays))
	for _, p := range CurveDays {
		pd := float64(p)
		cp := CurvePoint{Days: p}

		// Plain eligible-cohort numbers.
		for _, st := range cohort {
			if days(st.rel.PublishedAt, obsEnd) < pd {
				continue
			}
			cp.AtRisk++
			if d, ok := st.firstSecs[key]; ok && d <= pd {
				cp.Impacted++
			}
		}
		if p == 0 {
			// By definition nothing disclosed after publication has happened yet.
			if n >= minSample {
				cp.Pct, cp.EligiblePct = f64(0), f64(0)
			}
			pts = append(pts, cp)
			continue
		}
		if cp.AtRisk >= minSample {
			cp.EligiblePct = pct(cp.Impacted, cp.AtRisk)
			s := 1.0
			atRisk := n
			i := 0
			for i < n && obs[i].t <= pd {
				t := obs[i].t
				d, c := 0, 0
				for i < n && obs[i].t == t {
					if obs[i].event {
						d++
					} else {
						c++
					}
					i++
				}
				if d > 0 && atRisk > 0 {
					s *= 1 - float64(d)/float64(atRisk)
				}
				atRisk -= d + c
			}
			cp.Pct = f64(round1((1 - s) * 100))
		}
		pts = append(pts, cp)
	}
	// Cumulative incidence cannot decrease; guard against rounding artifacts.
	var last float64
	for i := range pts {
		if pts[i].Pct == nil {
			continue
		}
		if *pts[i].Pct < last {
			pts[i].Pct = f64(last)
		}
		last = *pts[i].Pct
	}
	return pts
}

// ---------------------------------------------------------------------------
// Disclosure buckets and time-to-first distribution.
// ---------------------------------------------------------------------------

func buildBuckets(cves map[string]*cveInfo, start, end time.Time) Disclosures {
	weekly := map[time.Time]*SeverityCounts{}
	monthly := map[time.Time]*SeverityCounts{}
	for _, ci := range cves {
		w, m := isoWeekStart(ci.disclosed), monthStart(ci.disclosed)
		if weekly[w] == nil {
			weekly[w] = &SeverityCounts{}
		}
		if monthly[m] == nil {
			monthly[m] = &SeverityCounts{}
		}
		weekly[w].add(ci.severity)
		monthly[m].add(ci.severity)
	}
	var d Disclosures
	for w := isoWeekStart(start); !w.After(end); w = w.AddDate(0, 0, 7) {
		b := Bucket{Start: fmtDate(w)}
		if c := weekly[w]; c != nil {
			b.SeverityCounts = *c
		}
		d.Weekly = append(d.Weekly, b)
	}
	for m := monthStart(start); !m.After(end); m = m.AddDate(0, 1, 0) {
		b := Bucket{Start: fmtDate(m)}
		if c := monthly[m]; c != nil {
			b.SeverityCounts = *c
		}
		d.Monthly = append(d.Monthly, b)
	}
	return d
}

var bandLabels = []string{
	"Within 24 hours", "1–7 days", "8–30 days", "31–60 days",
	"61–90 days", "91–180 days", "More than 180 days", "No newly disclosed CVEs observed",
}

func bandIndex(d float64) int {
	switch {
	case d <= 1:
		return 0
	case d <= 7:
		return 1
	case d <= 30:
		return 2
	case d <= 60:
		return 3
	case d <= 90:
		return 4
	case d <= 180:
		return 5
	default:
		return 6
	}
}

func buildTimeToFirst(cohort []*relState, obsEnd time.Time) TimeToFirst {
	counts := make([]int, len(bandLabels))
	var none []float64
	for _, st := range cohort {
		if d, ok := st.firstSecs["ALL"]; ok {
			counts[bandIndex(d)]++
		} else {
			counts[len(counts)-1]++
			none = append(none, days(st.rel.PublishedAt, obsEnd))
		}
	}
	t := TimeToFirst{CohortReleases: len(cohort)}
	for i, l := range bandLabels {
		t.Bands = append(t.Bands, TimeBand{Label: l, Releases: counts[i]})
	}
	if len(none) > 0 {
		sort.Float64s(none)
		t.NoCVEMinObservedDays = f64(round1(none[0]))
		t.NoCVEMedianObservedDays = median(none)
		t.NoCVEMaxObservedDays = f64(round1(none[len(none)-1]))
	}
	return t
}

// ---------------------------------------------------------------------------
// Methodology and findings.
// ---------------------------------------------------------------------------

func buildMethodology(opt Options, obsEnd time.Time, windowDays float64, rep Report, cves int) Methodology {
	sev := []string{"ALL"}
	if len(opt.Severities) > 0 {
		sev = nil
		for _, s := range opt.Severities {
			sev = append(sev, NormalizeSeverity(s))
		}
	}
	return Methodology{
		PeriodStart:    fmtDate(opt.PeriodStart),
		PeriodEnd:      fmtDate(opt.PeriodEnd),
		ObservationEnd: obsEnd.UTC().Format(time.RFC3339),
		GeneratedAt:    opt.Now.UTC().Format(time.RFC3339),
		SampleReleases: rep.Summary.ReleasesAnalyzed,
		SampleProjects: rep.Summary.ProjectsMonitored,
		SampleCVEs:     cves,
		DataSources: []string{
			"Ortelius release records (publication date = release build date; for GitHub releases this is the GitHub published_at timestamp)",
			"Ortelius SBOM-to-vulnerability matches (release2cve), validated against affected version ranges at ingest",
			"OSV.dev advisory data (original publication date and aliases) as stored in the Ortelius cve collection",
		},
		Calculations: []string{
			"A post-release vulnerability is a vulnerability whose earliest known public disclosure date is strictly later than the release publication date and that affects a package in that release's SBOM. Vulnerabilities already public at publication are never counted.",
			"Disclosure date is the original publication date, never the modification or ingestion date. Records published under several ids (GHSA, PYSEC, CVE) are merged by CVE alias and use the earliest known date.",
			"Unique CVEs count each vulnerability once for the whole report. Release-CVE associations count each (release, CVE) pair once; they are used only for per-release rates.",
			"Disclosure lens (counts, rates, weekly/monthly chart, project table): vulnerabilities disclosed inside the reporting period against all releases published on or before the period end.",
			"Publication-cohort lens (time to first CVE, exposure curve, impacted-within-N-days): releases published inside the reporting period, each observed from publication until the observation end.",
			"The exposure curve is a Kaplan-Meier cumulative-incidence estimate. Releases not yet observed for a full interval are censored, not counted as unaffected. Points with fewer than the minimum number of releases under observation are shown as N/A.",
			"Impacted-within-N-days percentages use only releases that have been observed for at least N days.",
			"Median days to first CVE is taken over impacted releases only, so it is biased low for young cohorts that have not had time to be hit.",
			"New CVEs per 100 release-months = unique release-CVE associations divided by total release-months of exposure in the period, times 100.",
			"Metrics that cannot be calculated from the available data are shown as N/A, never as zero.",
		},
		Limitations: []string{
			"Only OSV.dev data is ingested. NVD is not a separate source, so a CVE's disclosure date can be later than its original NVD publication when no earlier alias is stored.",
			"A release with no newly disclosed CVE is not vulnerability-free; it may simply have been observed for a short time (see the observation period).",
			"Availability of an upstream fix is not evidence that the fix was deployed. Published releases are not treated as deployed software.",
			"Releases without an SBOM or a usable publication date are excluded and counted under Data Quality.",
			"Direct versus transitive classification requires dependency-graph evidence on the match; where it is absent the dependency metrics are N/A.",
			"Fix dates are only available when stored on the match; otherwise fix-timing metrics are N/A.",
		},
		SeverityFilter:  sev,
		MinSample:       opt.MinSample,
		WindowDaysTotal: round1(windowDays),
	}
}

func buildFindings(rep Report, minSample int) []Finding {
	var out []Finding
	add := func(id, format string, args ...interface{}) {
		out = append(out, Finding{ID: id, Text: fmt.Sprintf(format, args...)})
	}
	s := rep.Summary

	if s.AvgHoursBetweenCVEs != nil && s.NewPostReleaseCVEs >= 2 {
		add("disclosure-frequency",
			"Every %s, a newly disclosed vulnerability impacts previously published open-source software in the monitored ecosystem.",
			humanHours(*s.AvgHoursBetweenCVEs))
	}
	for _, w := range rep.Rates.WithinDays {
		if w.Days == 90 && w.Pct != nil {
			add("impacted-90", "%s%% of monitored releases are impacted by newly disclosed vulnerabilities within 90 days of publication (%d of %d releases observed for at least 90 days).",
				trim(*w.Pct), w.Impacted, w.Eligible)
		}
	}
	if s.MedianDaysToFirstCVE != nil && rep.Cohort.Impacted >= minSample {
		add("median-first", "The median time between software publication and the first newly disclosed vulnerability is %s days among impacted releases.",
			trim(*s.MedianDaysToFirstCVE))
	}
	if s.HighCriticalCVEs > 0 && s.NewPostReleaseCVEs >= minSample {
		add("high-critical", "%d new critical and high-severity vulnerabilities were disclosed during the reporting period.", s.HighCriticalCVEs)
	}
	if rep.Rates.ProjectsImpactedPct != nil && s.ProjectsMonitored >= minSample {
		add("projects-impacted", "%s%% of monitored projects experienced new vulnerability exposure during the reporting period.",
			trim(*rep.Rates.ProjectsImpactedPct))
	}
	if s.DependencyExposure != nil && s.DependencyEvidence >= minSample {
		add("dependency", "%s%% of post-release vulnerability exposure originates from underlying software dependencies (transitive), based on %d vulnerabilities with dependency evidence.",
			trim(*s.DependencyExposure), s.DependencyEvidence)
	}
	return out
}

func trim(v float64) string {
	if v == math.Trunc(v) {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.1f", v)
}

func humanHours(h float64) string {
	switch {
	case h < 1:
		return "less than an hour"
	case h < 48:
		return fmt.Sprintf("%s hours", trim(math.Round(h*10)/10))
	default:
		return fmt.Sprintf("%s days (%s hours)", trim(math.Round(h/24*10)/10), trim(math.Round(h)))
	}
}