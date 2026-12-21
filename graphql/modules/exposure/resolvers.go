package exposure

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/arangodb/go-driver/v2/arangodb"
	"github.com/ortelius/ortelius/v12/database"
)

// ResolveReport loads the monitored releases and computes the report. The
// result is returned as a generic JSON value so the GraphQL layer can expose
// it through a single JSON scalar.
func ResolveReport(db database.DBConnection, p Params) (interface{}, error) {
	ctx := context.Background()
	now := time.Now().UTC()
	start, end, err := ResolvePeriod(p, now)
	if err != nil {
		return nil, err
	}

	userOrgs, err := loadUserOrgs(ctx, db, p.Username)
	if err != nil {
		return nil, err
	}
	if p.Mine && len(userOrgs) == 0 {
		// "My Software" with no organisations has nothing to analyse.
		return toJSON(Compute(nil, Options{Now: now, PeriodStart: start, PeriodEnd: end, Severities: p.Severities}))
	}

	releases, err := loadReleases(ctx, db, p, userOrgs, now, end)
	if err != nil {
		return nil, err
	}
	known, err := loadAliasDisclosures(ctx, db, releases)
	if err != nil {
		return nil, err
	}
	applyDependencyFilter(releases, p.Dependency)

	rep := Compute(releases, Options{
		Now: now, PeriodStart: start, PeriodEnd: end,
		Severities:          p.Severities,
		KnownDisclosure:     known,
		IncludeAssociations: p.IncludeAssociations,
	})
	if err := fillSinceLatest(ctx, db, p, userOrgs, now, &rep.Summary); err != nil {
		return nil, err
	}
	return toJSON(rep)
}

func toJSON(rep Report) (interface{}, error) {
	raw, err := json.Marshal(rep)
	if err != nil {
		return nil, err
	}
	var out interface{}
	return out, json.Unmarshal(raw, &out)
}

// loadUserOrgs returns the organisations behind "My Software": the ones the
// user belongs to plus the ones they monitor (favorite orgs).
func loadUserOrgs(ctx context.Context, db database.DBConnection, username string) ([]string, error) {
	if username == "" {
		return nil, nil
	}
	cursor, err := db.Database.Query(ctx, `FOR u IN users FILTER u.username == @username LIMIT 1 RETURN UNION_DISTINCT(u.orgs || [], u.favorite_orgs || [])`,
		&arangodb.QueryOptions{BindVars: map[string]interface{}{"username": username}})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()
	var orgs []string
	if cursor.HasMore() {
		if _, err := cursor.ReadDocument(ctx, &orgs); err != nil {
			return nil, err
		}
	}
	return orgs, nil
}

// releaseQuery returns one row per release with only its POST-RELEASE
// vulnerability links, so the volume is bounded by what the report counts
// rather than by every CVE a release has ever had. Releases whose build date
// is missing or implausible come back with an empty association list and are
// reported as data-quality gaps by Compute.
//
// It reads release2cve through idx_release2cve_from_cover (the same covering
// index the dashboard uses). The package ecosystem is not computed: reading every
// package URL of every SBOM was the most expensive step and no filter uses it.
const releaseQuery = `
FOR r IN release
	FILTER (@mine ? r.org IN @userOrgs : r.is_public == true)
	FILTER @org == "" OR r.org == @org
	FILTER @project == "" OR r.name == @project
	LET bts = (r.builddate != null AND DATE_TIMESTAMP(r.builddate) > DATE_TIMESTAMP("2000-01-01"))
		? DATE_TIMESTAMP(r.builddate) : null
	FILTER bts == null OR bts <= @endTs
	LET sbomId = FIRST(FOR e IN release2sbom FILTER e._from == r._id LIMIT 1 RETURN e._to)
	LET assoc = (sbomId == null OR bts == null) ? [] : (
		FOR e IN release2cve OPTIONS { indexHint: "idx_release2cve_from_cover" }
			FILTER e._from == r._id
			LET c = DOCUMENT(e._to)
			FILTER c != null
			LET pts = c.published != null ? DATE_TIMESTAMP(c.published) : null
			FILTER pts == null OR (pts > bts AND pts <= @endTs)
			RETURN {
				id: c.id, aliases: c.aliases, published: c.published,
				severity: (c.severity == null OR LENGTH(c.severity) == 0) ? "UNKNOWN" : e.severity_rating,
				package: e.package_base, scope: e.scope, fixed_at: e.fixed_at
			}
	)
	RETURN {
		project: r.name, version: r.version,
		published: bts == null ? null : DATE_ISO8601(bts),
		has_sbom: sbomId != null, assoc: assoc
	}
`

type releaseRow struct {
	Project   string  `json:"project"`
	Version   string  `json:"version"`
	Published *string `json:"published"`
	HasSBOM   bool    `json:"has_sbom"`
	Assoc     []struct {
		ID        string   `json:"id"`
		Aliases   []string `json:"aliases"`
		Published *string  `json:"published"`
		Severity  string   `json:"severity"`
		Package   string   `json:"package"`
		Scope     *string  `json:"scope"`
		FixedAt   *string  `json:"fixed_at"`
	} `json:"assoc"`
}

func loadReleases(ctx context.Context, db database.DBConnection, p Params, userOrgs []string, now, end time.Time) ([]Release, error) {
	if userOrgs == nil {
		userOrgs = []string{}
	}
	cursor, err := db.Database.Query(ctx, releaseQuery, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{
			"mine":     p.Mine,
			"userOrgs": userOrgs,
			"org":      p.Org,
			"project":  p.Project,
			"endTs":    end.UnixMilli(),
		},
		BatchSize: 2000,
	})
	if err != nil {
		return nil, fmt.Errorf("loading releases: %w", err)
	}
	defer cursor.Close()

	var out []Release
	for cursor.HasMore() {
		var row releaseRow
		if _, err := cursor.ReadDocument(ctx, &row); err != nil {
			return nil, err
		}
		r := Release{Project: row.Project, Version: row.Version, HasSBOM: row.HasSBOM, PublishedAt: parseTS(row.Published)}
		for _, a := range row.Assoc {
			as := Association{
				ID: a.ID, Aliases: a.Aliases, DisclosedAt: parseTS(a.Published),
				Severity: NormalizeSeverity(a.Severity), Package: a.Package, FixedAt: parseTS(a.FixedAt),
			}
			if a.Scope != nil {
				as.Scope = strings.ToLower(*a.Scope)
			}
			r.Associations = append(r.Associations, as)
		}
		out = append(out, r)
	}
	return out, nil
}

// loadAliasDisclosures fetches the publication date of every id and alias seen
// on the matched vulnerabilities. A CVE record behind a GHSA advisory (or the
// reverse) may carry an earlier original disclosure date even when only one of
// the two is linked to the release.
func loadAliasDisclosures(ctx context.Context, db database.DBConnection, releases []Release) (map[string]time.Time, error) {
	seen := map[string]bool{}
	var ids []string
	for i := range releases {
		for _, a := range releases[i].Associations {
			for _, id := range append([]string{a.ID}, a.Aliases...) {
				if id != "" && !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
		}
	}
	known := make(map[string]time.Time, len(ids))
	const batch = 2000
	for i := 0; i < len(ids); i += batch {
		j := i + batch
		if j > len(ids) {
			j = len(ids)
		}
		cursor, err := db.Database.Query(ctx,
			`FOR c IN cve FILTER c.id IN @ids AND c.published != null RETURN { id: c.id, published: c.published }`,
			&arangodb.QueryOptions{BindVars: map[string]interface{}{"ids": ids[i:j]}})
		if err != nil {
			return nil, fmt.Errorf("loading alias disclosure dates: %w", err)
		}
		for cursor.HasMore() {
			var row struct {
				ID        string  `json:"id"`
				Published *string `json:"published"`
			}
			if _, err := cursor.ReadDocument(ctx, &row); err != nil {
				cursor.Close()
				return nil, err
			}
			if t := parseTS(row.Published); !t.IsZero() {
				known[row.ID] = t
			}
		}
		cursor.Close()
	}
	return known, nil
}

// applyDependencyFilter keeps only associations with the requested scope. When
// a direct/transitive view is requested, links with no scope evidence are
// dropped (they cannot be classified), which the data-quality block reflects.
func applyDependencyFilter(releases []Release, dependency string) {
	if dependency != ScopeDirect && dependency != ScopeTransitive {
		return
	}
	for i := range releases {
		kept := releases[i].Associations[:0]
		for _, a := range releases[i].Associations {
			if a.Scope == dependency {
				kept = append(kept, a)
			}
		}
		releases[i].Associations = kept
	}
}

// Options for the filter drop-downs: the organisations (software collections)
// and projects visible in the chosen scope.
const optionsQuery = `
LET rows = (
	FOR r IN release
		FILTER (@mine ? r.org IN @userOrgs : r.is_public == true)
		COLLECT org = r.org, project = r.name
		RETURN { org, project }
)
RETURN {
	orgs: SORTED_UNIQUE(rows[*].org),
	projects: SORTED_UNIQUE(rows[*].project)
}
`

// ResolveOptions returns the filter options for the report.
func ResolveOptions(db database.DBConnection, mine bool, username string) (interface{}, error) {
	ctx := context.Background()
	userOrgs, err := loadUserOrgs(ctx, db, username)
	if err != nil {
		return nil, err
	}
	if userOrgs == nil {
		userOrgs = []string{}
	}
	cursor, err := db.Database.Query(ctx, optionsQuery, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{"mine": mine, "userOrgs": userOrgs},
	})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()
	var out map[string]interface{}
	if cursor.HasMore() {
		if _, err := cursor.ReadDocument(ctx, &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}