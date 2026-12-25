package database

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/arangodb/go-driver/v2/arangodb"
)

// The release_stats collection holds the figures the org dashboard aggregates,
// one document per latest release, keyed by the release's _key. They are
// computed when data changes rather than when the page is rendered: anything
// that writes release, release2cve or sync data must call RefreshReleaseStats.

// Counts are kept for each severity filter the dashboard offers: all, and
// CVSS score at or above low, medium, high and critical.
const releaseStatsQuery = `
FOR name IN @names
    LET total_versions = LENGTH(FOR v IN release FILTER v.name == name RETURN 1)
    FOR latest IN release
        FILTER latest.name == name AND latest.is_latest == true

        LET previous = FIRST(
            FOR v IN release
                FILTER v.name == name AND v._key != latest._key
                SORT v.version_major DESC, v.version_minor DESC, v.version_patch DESC,
                    v.version_prerelease ASC, v.version DESC
                LIMIT 1
                RETURN v
        )

        LET sbomData = FIRST(FOR s IN 1..1 OUTBOUND latest release2sbom LIMIT 1 RETURN s._id)
        LET dependency_count = sbomData == null ? 0 : LENGTH(
            FOR edge IN sbom2purl
                FILTER edge._from == sbomData
                COLLECT fullPurl = edge.full_purl
                RETURN 1
        )

        LET synced_endpoint_names = (
            FOR s IN sync
                FILTER s.release_name == latest.name AND s.release_version == latest.version
                RETURN s.endpoint_name
        )

        LET build_ts = (
            latest.builddate != null AND DATE_TIMESTAMP(latest.builddate) > DATE_TIMESTAMP("2000-01-01")
                ? DATE_TIMESTAMP(latest.builddate)
                : null
        )

        LET matches = (
            FOR e IN release2cve
                FILTER e._from == latest._id
                LET pub = build_ts == null ? null : DOCUMENT(e._to).published
                RETURN {
                    cveId: e.cve_id, package: e.package_purl, severity: e.severity_rating,
                    score: e.cvss_base_score,
                    pub_ts: pub != null AND DATE_TIMESTAMP(pub) > build_ts ? DATE_TIMESTAMP(pub) : null
                }
        )

        LET by_severity = MERGE(
            FOR level IN [
                { key: "all", min: 0.0 }, { key: "low", min: 0.1 }, { key: "medium", min: 4.0 },
                { key: "high", min: 7.0 }, { key: "critical", min: 9.0 }
            ]
                LET kept = (FOR m IN matches FILTER level.min == 0.0 OR m.score >= level.min RETURN m)
                LET unique = (
                    FOR m IN kept
                        COLLECT cveId = m.cveId, package = m.package, severity = m.severity
                        RETURN { severity }
                )
                LET since = (
                    FOR m IN kept
                        FILTER m.pub_ts != null
                        COLLECT cveId = m.cveId, package = m.package, severity = m.severity
                            AGGREGATE pub_ts = MIN(m.pub_ts)
                        RETURN { severity, pub_ts }
                )
                RETURN {
                    [level.key]: {
                        vulnerability_count: LENGTH(unique),
                        max_severity: LENGTH(kept) > 0 ? MAX(kept[*].score) : 0,
                        critical: LENGTH(unique[* FILTER CURRENT.severity == "CRITICAL"]),
                        high: LENGTH(unique[* FILTER CURRENT.severity == "HIGH"]),
                        medium: LENGTH(unique[* FILTER CURRENT.severity == "MEDIUM"]),
                        low: LENGTH(unique[* FILTER CURRENT.severity == "LOW"]),
                        since_total: LENGTH(since),
                        since_critical: LENGTH(since[* FILTER CURRENT.severity == "CRITICAL"]),
                        since_high: LENGTH(since[* FILTER CURRENT.severity == "HIGH"]),
                        since_medium: LENGTH(since[* FILTER CURRENT.severity == "MEDIUM"]),
                        since_low: LENGTH(since[* FILTER CURRENT.severity == "LOW"]),
                        since_oldest_ts: LENGTH(since) > 0 ? MIN(since[*].pub_ts) : null
                    }
                }
        )

        LET previous_vulnerability_count = previous == null ? null : LENGTH(
            FOR e IN release2cve
                FILTER e._from == previous._id
                COLLECT cveId = e.cve_id, package = e.package_purl
                RETURN 1
        )

        INSERT {
            _key: latest._key,
            name: name,
            total_versions: total_versions,
            dependency_count: dependency_count,
            synced_endpoint_names: synced_endpoint_names,
            previous_vulnerability_count: previous_vulnerability_count,
            by_severity: by_severity,
            updated_at: DATE_ISO8601(DATE_NOW())
        } INTO release_stats OPTIONS { overwriteMode: "replace" }
`

// releaseStatsBatch bounds how many release names one query recomputes.
const releaseStatsBatch = 100

// SeverityStatsKey maps the dashboard's severity filter to its key in by_severity.
func SeverityStatsKey(severity string) string {
	switch key := strings.ToLower(strings.TrimSpace(severity)); key {
	case "low", "medium", "high", "critical":
		return key
	}
	return "all"
}

// RefreshReleaseStats recomputes the stats of the named releases. It is safe to
// repeat.
func RefreshReleaseStats(ctx context.Context, db arangodb.Database, names ...string) error {
	names = slices.Clone(names)
	slices.Sort(names)
	names = slices.Compact(names)

	for batch := range slices.Chunk(names, releaseStatsBatch) {
		cursor, err := db.Query(ctx, releaseStatsQuery, &arangodb.QueryOptions{
			BindVars: map[string]interface{}{"names": batch},
		})
		if err != nil {
			return fmt.Errorf("failed to refresh release stats: %w", err)
		}
		cursor.Close()
	}
	return nil
}

// RefreshReleaseStatsByID recomputes the stats of the releases with these
// document IDs ("release/<key>").
func RefreshReleaseStatsByID(ctx context.Context, db arangodb.Database, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	names, err := queryStrings(ctx, db,
		`FOR id IN @ids LET r = DOCUMENT(id) FILTER r != null RETURN DISTINCT r.name`,
		map[string]interface{}{"ids": ids})
	if err != nil {
		return err
	}
	return RefreshReleaseStats(ctx, db, names...)
}

// RefreshAllReleaseStats recomputes the stats of every release.
func RefreshAllReleaseStats(ctx context.Context, db arangodb.Database) error {
	names, err := queryStrings(ctx, db,
		`FOR r IN release FILTER r.is_latest == true RETURN DISTINCT r.name`, nil)
	if err != nil {
		return err
	}
	return RefreshReleaseStats(ctx, db, names...)
}

func queryStrings(ctx context.Context, db arangodb.Database, query string, vars map[string]interface{}) ([]string, error) {
	cursor, err := db.Query(ctx, query, &arangodb.QueryOptions{BindVars: vars})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	var out []string
	for cursor.HasMore() {
		var value string
		if _, err := cursor.ReadDocument(ctx, &value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, nil
}
