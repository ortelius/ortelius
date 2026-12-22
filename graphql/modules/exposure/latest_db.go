package exposure

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/arangodb/go-driver/v2/arangodb"
	"github.com/ortelius/ortelius/v12/database"
)

// latestReleaseQuery returns, for every project in scope, its most recently
// published release and that release's vulnerability links disclosed after its
// publication date.
const latestReleaseQuery = `
FOR r IN release
	FILTER (@mine ? r.org IN @userOrgs : r.is_public == true)
	FILTER @org == "" OR r.org == @org
	FILTER @project == "" OR r.name == @project
	LET bts = (r.builddate != null AND DATE_TIMESTAMP(r.builddate) > DATE_TIMESTAMP("2000-01-01"))
		? DATE_TIMESTAMP(r.builddate) : null
	FILTER bts != null AND bts <= @nowTs
	COLLECT org = r.org, project = r.name INTO g = { key: r._id, version: r.version, since: bts }
	LET latest = FIRST(FOR x IN g SORT x.since DESC LIMIT 1 RETURN x)
	LET assoc = (
		FOR e IN release2cve OPTIONS { indexHint: "idx_release2cve_from_cover" }
			FILTER e._from == latest.key
			LET c = DOCUMENT(e._to)
			FILTER c != null
			LET pts = c.published != null ? DATE_TIMESTAMP(c.published) : null
			FILTER pts == null OR (pts > latest.since AND pts <= @nowTs)
			RETURN {
				id: c.id, aliases: c.aliases, published: c.published,
				severity: (c.severity == null OR LENGTH(c.severity) == 0) ? "UNKNOWN" : e.severity_rating,
				package: e.package_base
			}
	)
	RETURN { org: org, project: project, version: latest.version, since: DATE_ISO8601(latest.since), assoc: assoc }
`

// latestDeploymentQuery is the same, counting from the time each project's most
// recently deployed release was last synced to an endpoint. A deployment is a
// row in the sync collection (release name and version, endpoint, synced_at).
const latestDeploymentQuery = `
FOR r IN release
	FILTER (@mine ? r.org IN @userOrgs : r.is_public == true)
	FILTER @org == "" OR r.org == @org
	FILTER @project == "" OR r.name == @project
	LET lastSync = FIRST(
		FOR s IN sync OPTIONS { indexHint: "sync_release_name_version" }
			FILTER s.release_name == r.name AND s.release_version == r.version
			SORT DATE_TIMESTAMP(s.synced_at) DESC
			LIMIT 1
			RETURN { ts: DATE_TIMESTAMP(s.synced_at), endpoint: s.endpoint_name }
	)
	LET dts = lastSync.ts
	FILTER dts != null AND dts <= @nowTs
	COLLECT org = r.org, project = r.name INTO g = { key: r._id, version: r.version, since: dts, endpoint: lastSync.endpoint }
	LET latest = FIRST(FOR x IN g SORT x.since DESC LIMIT 1 RETURN x)
	LET assoc = (
		FOR e IN release2cve OPTIONS { indexHint: "idx_release2cve_from_cover" }
			FILTER e._from == latest.key
			LET c = DOCUMENT(e._to)
			FILTER c != null
			LET pts = c.published != null ? DATE_TIMESTAMP(c.published) : null
			FILTER pts == null OR (pts > latest.since AND pts <= @nowTs)
			RETURN {
				id: c.id, aliases: c.aliases, published: c.published,
				severity: (c.severity == null OR LENGTH(c.severity) == 0) ? "UNKNOWN" : e.severity_rating,
				package: e.package_base
			}
	)
	RETURN { org: org, project: project, version: latest.version, endpoint: latest.endpoint, since: DATE_ISO8601(latest.since), assoc: assoc }
`

type latestRow struct {
	Org      string  `json:"org"`
	Project  string  `json:"project"`
	Endpoint string  `json:"endpoint"`
	Version  string  `json:"version"`
	Since    *string `json:"since"`
	Assoc    []struct {
		ID        string   `json:"id"`
		Aliases   []string `json:"aliases"`
		Published *string  `json:"published"`
		Severity  string   `json:"severity"`
		Package   string   `json:"package"`
	} `json:"assoc"`
}

func loadLatest(ctx context.Context, db database.DBConnection, query string, p Params, userOrgs []string, now time.Time) ([]Latest, error) {
	if userOrgs == nil {
		userOrgs = []string{}
	}
	cursor, err := db.Database.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{
			"mine":     p.Mine,
			"userOrgs": userOrgs,
			"org":      p.Org,
			"project":  p.Project,
			"nowTs":    now.UnixMilli(),
		},
		BatchSize: 2000,
	})
	if err != nil {
		return nil, fmt.Errorf("loading latest releases: %w", err)
	}
	defer cursor.Close()

	var out []Latest
	for cursor.HasMore() {
		var row latestRow
		if _, err := cursor.ReadDocument(ctx, &row); err != nil {
			return nil, err
		}
		l := Latest{Org: row.Org, Endpoint: row.Endpoint, Project: row.Project, Version: row.Version, Since: parseTS(row.Since)}
		for _, a := range row.Assoc {
			l.Associations = append(l.Associations, Association{
				ID: a.ID, Aliases: a.Aliases, DisclosedAt: parseTS(a.Published),
				Severity: NormalizeSeverity(a.Severity), Package: a.Package,
			})
		}
		out = append(out, l)
	}
	return out, nil
}

// fillSinceLatest sets the "since the last release" and "since the last
// deployment" figures on the summary. The deployment figure stays nil when no
// project in scope has a deployment, so the screen can say so.
func fillSinceLatest(ctx context.Context, db database.DBConnection, p Params, userOrgs []string, now time.Time, s *Summary) error {
	rel, err := loadLatest(ctx, db, latestReleaseQuery, p, userOrgs, now)
	if err != nil {
		return err
	}
	dep, err := loadLatest(ctx, db, latestDeploymentQuery, p, userOrgs, now)
	if err != nil {
		return err
	}

	known, err := loadAliasDisclosuresFor(ctx, db, append(append([]Latest{}, rel...), dep...))
	if err != nil {
		return err
	}

	s.CVEsSinceLastRelease, s.ReleaseBreakdown = CountByProject(rel, p.Severities, known, now)
	s.LastReleaseProjects = len(rel)
	s.LastDeploymentProjects = len(dep)
	if len(dep) > 0 {
		n, breakdown := CountByProject(dep, p.Severities, known, now)
		s.DeploymentBreakdown = breakdown
		s.CVEsSinceLastDeploy = &n
	}
	return nil
}

// loadAliasDisclosuresFor reuses the alias lookup used by the main report.
func loadAliasDisclosuresFor(ctx context.Context, db database.DBConnection, items []Latest) (map[string]time.Time, error) {
	shells := make([]Release, 0, len(items))
	for i := range items {
		shells = append(shells, Release{Project: strings.TrimSpace(items[i].Project), Associations: items[i].Associations})
	}
	return loadAliasDisclosures(ctx, db, shells)
}