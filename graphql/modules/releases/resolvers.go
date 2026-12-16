// Package releases implements the resolvers for release data.
package releases

import (
	"context"
	"encoding/json"
	"net/url"

	"github.com/arangodb/go-driver/v2/arangodb"
	"github.com/google/osv-scanner/pkg/models"
	"github.com/ortelius/ortelius/v12/database"
	"github.com/ortelius/ortelius/v12/util"
)

// Helper functions for safe pointer access
func getStringValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func getFloatValue(f *float64) float64 {
	if f == nil {
		return 0.0
	}
	return *f
}

// ResolveReleaseVulnerabilities fetches vulnerabilities associated with a specific release.
func ResolveReleaseVulnerabilities(db database.DBConnection, name, version string) ([]map[string]interface{}, error) {
	ctx := context.Background()

	decodedName, err := url.QueryUnescape(name)
	if err != nil {
		decodedName = name
	}

	query := `
		FOR release IN release
			FILTER release.name == @name AND release.version == @version
			
			FOR cve, edge IN 1..1 OUTBOUND release release2cve
				RETURN {
					cve_id: cve.id,
					summary: cve.summary,
					details: cve.details,
					severity: cve.severity,
					severity_score: cve.database_specific.cvss_base_score,
					severity_rating: cve.database_specific.severity_rating,
					published: cve.published,
					modified: cve.modified,
					aliases: cve.aliases,
					package: edge.package_purl,
					package_version: edge.package_version,
					full_purl: edge.package_purl,
					all_affected: cve.affected
				}
	`
	cursor, err := db.Database.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{
			"name":    decodedName,
			"version": version,
		},
	})
	if err != nil {
		return []map[string]interface{}{}, err
	}
	defer cursor.Close()

	var vulnerabilities []map[string]interface{}
	seen := make(map[string]bool)

	type CVEResult struct {
		CveID          string                   `json:"cve_id"`
		Summary        string                   `json:"summary"`
		Details        string                   `json:"details"`
		SeverityScore  float64                  `json:"severity_score"`
		SeverityRating string                   `json:"severity_rating"`
		Published      string                   `json:"published"`
		Modified       string                   `json:"modified"`
		Aliases        []string                 `json:"aliases"`
		Package        string                   `json:"package"`
		PackageVersion string                   `json:"package_version"`
		FullPurl       string                   `json:"full_purl"`
		AllAffected    []map[string]interface{} `json:"all_affected"`
		Severity       []map[string]interface{} `json:"severity"`
	}

	for cursor.HasMore() {
		var result CVEResult
		_, err := cursor.ReadDocument(ctx, &result)
		if err != nil {
			continue
		}

		key := result.CveID + ":" + result.Package
		if seen[key] {
			continue
		}
		seen[key] = true

		var cvssScore string
		for _, sev := range result.Severity {
			if sevType, ok := sev["type"].(string); ok && sevType == "CVSS_V3" {
				if score, ok := sev["score"].(string); ok {
					cvssScore = score
					break
				}
			}
		}

		vulnerabilities = append(vulnerabilities, map[string]interface{}{
			"cve_id":           result.CveID,
			"summary":          result.Summary,
			"details":          result.Details,
			"severity_score":   result.SeverityScore,
			"severity_rating":  result.SeverityRating,
			"cvss_v3_score":    cvssScore,
			"published":        result.Published,
			"modified":         result.Modified,
			"aliases":          result.Aliases,
			"package":          result.Package,
			"affected_version": result.PackageVersion,
			"full_purl":        result.FullPurl,
			"fixed_in":         util.ExtractApplicableFixedVersion(result.PackageVersion, convertToModelsAffected(result.AllAffected)),
		})
	}

	return vulnerabilities, nil
}

// ResolveAffectedEndpoints fetches endpoints where a specific release is deployed.
func ResolveAffectedEndpoints(db database.DBConnection, name, version string) ([]map[string]interface{}, error) {
	ctx := context.Background()

	query := `
		FOR sync IN sync
			FILTER sync.release_name == @name AND sync.release_version == @version
			FOR endpoint IN endpoint
				FILTER endpoint.name == sync.endpoint_name
				LIMIT 1
				RETURN {
					endpoint_name: endpoint.name,
					endpoint_url: endpoint.name,
					endpoint_type: endpoint.endpoint_type,
					environment: endpoint.environment,
					last_sync: sync.synced_at,
					status: "active"
				}
	`

	cursor, err := db.Database.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{
			"name":    name,
			"version": version,
		},
	})
	if err != nil {
		return []map[string]interface{}{}, nil
	}
	defer cursor.Close()

	type EndpointResult struct {
		EndpointName string `json:"endpoint_name"`
		EndpointURL  string `json:"endpoint_url"`
		EndpointType string `json:"endpoint_type"`
		Environment  string `json:"environment"`
		LastSync     string `json:"last_sync"`
		Status       string `json:"status"`
	}

	var endpoints []map[string]interface{}
	for cursor.HasMore() {
		var result EndpointResult
		_, err := cursor.ReadDocument(ctx, &result)
		if err != nil {
			continue
		}

		endpoints = append(endpoints, map[string]interface{}{
			"endpoint_name": result.EndpointName,
			"endpoint_url":  result.EndpointURL,
			"endpoint_type": result.EndpointType,
			"environment":   result.Environment,
			"last_sync":     result.LastSync,
			"status":        result.Status,
		})
	}

	if endpoints == nil {
		return []map[string]interface{}{}, nil
	}
	return endpoints, nil
}

// ResolveAffectedReleases updated to count unique CVE ID + Package combinations.
func ResolveAffectedReleases(db database.DBConnection, severity string, org string) ([]interface{}, error) {
	ctx := context.Background()
	severityScore := util.GetSeverityScore(severity)

	// Visibility: a release is visible to an org if the org owns it, or if one of
	// the org's endpoints has a sync row for that exact release name+version.
	//
	// The visible set is resolved once, driving from the org's (few) endpoints
	// through the sync index to the matching releases. The previous form put a
	// correlated sync->endpoint subquery inside the per-release FILTER, which
	// re-scanned sync for every release the org does not own (over 100K
	// iterations on the reporting system, ~6s) and could not use any index on
	// release.org. Requires the endpoint_org_name index (see database.go).
	//
	// When @org == "" the FILTER below folds to true and every release is
	// visible; the @org != "" guards make the visibility LETs evaluate to empty.
	query := `
		LET orgEndpointNames = (
			FOR e IN endpoint
				FILTER @org != "" AND e.org == @org
				RETURN e.name
		)
		LET syncedPairs = (
			FOR epName IN orgEndpointNames
				FOR s IN sync
					FILTER s.endpoint_name == epName
					RETURN DISTINCT { name: s.release_name, version: s.release_version }
		)
		LET visibleKeys = UNION_DISTINCT(
			(FOR r IN release FILTER @org != "" AND r.org == @org RETURN r._key),
			(FOR p IN syncedPairs
				FOR r IN release
					FILTER r.name == p.name AND r.version == p.version
					RETURN r._key)
		)

		FOR r IN release
			FILTER @org == "" OR r._key IN visibleKeys
			COLLECT name = r.name INTO groupedReleases = r

			LET latestRelease = (
				FOR release IN groupedReleases
					SORT release.version_major DESC,
						release.version_minor DESC,
						release.version_patch DESC,
						release.version_prerelease ASC,
						release.version DESC
					LIMIT 1
					RETURN release
			)[0]
			
			LET versionCount = LENGTH(groupedReleases)

			LET sbomData = (
				FOR s IN 1..1 OUTBOUND latestRelease release2sbom
					LIMIT 1
					RETURN { id: s._id }
			)[0]

			LET dependencyCount = (
				FILTER sbomData != null
				FOR edge IN sbom2purl
					FILTER edge._from == sbomData.id
					COLLECT fullPurl = edge.full_purl
					RETURN 1
			)

			LET syncCount = (
				FOR sync IN sync
					FILTER sync.release_name == latestRelease.name 
					AND sync.release_version == latestRelease.version
					COLLECT WITH COUNT INTO count
					RETURN count
			)[0]

			LET cveMatches = (
				FOR cve, edge IN 1..1 OUTBOUND latestRelease release2cve
                    FILTER @severityScore == 0.0 OR cve.database_specific.cvss_base_score >= @severityScore
                    
                    RETURN {
                        cve_id: cve.id,
                        cve_summary: cve.summary,
                        cve_details: cve.details,
                        cve_severity_score: cve.database_specific.cvss_base_score,
                        cve_severity_rating: cve.database_specific.severity_rating,
                        cve_published: cve.published,
                        cve_modified: cve.modified,
                        cve_aliases: cve.aliases,
                        all_affected: cve.affected, 
                        package: edge.package_purl,
                        version: edge.package_version,
                        full_purl: edge.package_purl
                    }
			)

			LET maxSeverity = LENGTH(cveMatches) > 0 ? MAX(cveMatches[*].cve_severity_score) : 0
			
			LET uniqueInstances = (
				FOR match IN cveMatches
					COLLECT cveId = match.cve_id, package = match.package
					RETURN 1
			)
			LET vulnerabilityCount = LENGTH(uniqueInstances)
			
			LET previousRelease = (
				FOR release IN groupedReleases
					FILTER release._key != latestRelease._key
					SORT release.version_major DESC,
						release.version_minor DESC,
						release.version_patch DESC,
						release.version_prerelease ASC,
						release.version DESC
					LIMIT 1
					RETURN release
			)[0]
			
			LET prevVulnCount = previousRelease != null ? LENGTH(
				FOR e IN release2cve OPTIONS { indexHint: "idx_release2cve_from_cover" }
					FILTER e._from == previousRelease._id
					COLLECT cveId = e.cve_id, package = e.package_purl
					RETURN 1
			) : null
			
			LET vulnerabilityCountDelta = prevVulnCount != null ? (vulnerabilityCount - prevVulnCount) : null

			RETURN {
				release_name: latestRelease.name,
				latest_version: latestRelease.version,
				is_latest: true,
				version_major: latestRelease.version_major,
				version_minor: latestRelease.version_minor,
				version_patch: latestRelease.version_patch,
				version_prerelease: latestRelease.version_prerelease,
				version_count: versionCount,
				content_sha: latestRelease.contentsha,
				project_type: latestRelease.projecttype,
				openssf_scorecard_score: latestRelease.openssf_scorecard_score,
				synced_endpoint_count: syncCount,
				dependency_count: LENGTH(dependencyCount),
				max_severity: maxSeverity,
				vulnerability_count: vulnerabilityCount,
				vulnerability_count_delta: vulnerabilityCountDelta,
				cve_matches: cveMatches
			}
			`

	cursor, err := db.Database.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{
			"severityScore": severityScore,
			"org":           org,
		},
	})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	type AggregatedRelease struct {
		ReleaseName             string   `json:"release_name"`
		LatestVersion           string   `json:"latest_version"`
		VersionMajor            *int     `json:"version_major"`
		VersionMinor            *int     `json:"version_minor"`
		VersionPatch            *int     `json:"version_patch"`
		VersionPrerelease       string   `json:"version_prerelease"`
		VersionCount            int      `json:"version_count"`
		IsLatest                bool     `json:"is_latest"`
		ContentSha              string   `json:"content_sha"`
		ProjectType             string   `json:"project_type"`
		OpenSSFScorecardScore   *float64 `json:"openssf_scorecard_score"`
		SyncedEndpointCount     int      `json:"synced_endpoint_count"`
		DependencyCount         int      `json:"dependency_count"`
		MaxSeverity             *float64 `json:"max_severity"`
		VulnerabilityCount      int      `json:"vulnerability_count"`
		VulnerabilityCountDelta *int     `json:"vulnerability_count_delta"`
		CveMatches              []struct {
			CveID             *string                  `json:"cve_id"`
			CveSummary        *string                  `json:"cve_summary"`
			CveDetails        *string                  `json:"cve_details"`
			CveSeverityScore  *float64                 `json:"cve_severity_score"`
			CveSeverityRating *string                  `json:"cve_severity_rating"`
			CvePublished      *string                  `json:"cve_published"`
			CveModified       *string                  `json:"cve_modified"`
			CveAliases        []string                 `json:"cve_aliases"`
			AllAffected       []map[string]interface{} `json:"all_affected"`
			Package           string                   `json:"package"`
			Version           string                   `json:"version"`
			FullPurl          string                   `json:"full_purl"`
		} `json:"cve_matches"`
	}

	var results []interface{}

	for cursor.HasMore() {
		var aggRelease AggregatedRelease
		_, err := cursor.ReadDocument(ctx, &aggRelease)
		if err != nil {
			continue
		}

		releaseKey := aggRelease.ReleaseName + ":" + aggRelease.LatestVersion
		seen := make(map[string]bool)

		for _, cveMatch := range aggRelease.CveMatches {
			var cveID string
			if cveMatch.CveID != nil {
				cveID = *cveMatch.CveID
			}
			cveKey := releaseKey + ":" + cveID + ":" + cveMatch.Package + ":" + cveMatch.Version

			if !seen[cveKey] {
				seen[cveKey] = true

				result := map[string]interface{}{
					"cve_id":                    cveID,
					"summary":                   getStringValue(cveMatch.CveSummary),
					"details":                   getStringValue(cveMatch.CveDetails),
					"severity_score":            getFloatValue(cveMatch.CveSeverityScore),
					"severity_rating":           getStringValue(cveMatch.CveSeverityRating),
					"published":                 getStringValue(cveMatch.CvePublished),
					"modified":                  getStringValue(cveMatch.CveModified),
					"aliases":                   cveMatch.CveAliases,
					"package":                   cveMatch.Package,
					"affected_version":          cveMatch.Version,
					"full_purl":                 cveMatch.FullPurl,
					"release_name":              aggRelease.ReleaseName,
					"release_version":           aggRelease.LatestVersion,
					"version_count":             aggRelease.VersionCount,
					"content_sha":               aggRelease.ContentSha,
					"project_type":              aggRelease.ProjectType,
					"openssf_scorecard_score":   aggRelease.OpenSSFScorecardScore,
					"dependency_count":          aggRelease.DependencyCount,
					"synced_endpoint_count":     aggRelease.SyncedEndpointCount,
					"vulnerability_count":       aggRelease.VulnerabilityCount,
					"vulnerability_count_delta": aggRelease.VulnerabilityCountDelta,
					"is_latest":                 aggRelease.IsLatest,
				}

				if len(cveMatch.AllAffected) > 0 {
					result["fixed_in"] = util.ExtractApplicableFixedVersion(cveMatch.Version, convertToModelsAffected(cveMatch.AllAffected))
				}

				results = append(results, result)
			}
		}

		if len(aggRelease.CveMatches) == 0 {
			releaseOnlyKey := releaseKey + ":NO_CVES"
			if !seen[releaseOnlyKey] {
				seen[releaseOnlyKey] = true

				results = append(results, map[string]interface{}{
					"cve_id":                    nil,
					"summary":                   nil,
					"details":                   nil,
					"severity_score":            nil,
					"severity_rating":           nil,
					"published":                 nil,
					"modified":                  nil,
					"aliases":                   []string{},
					"package":                   nil,
					"affected_version":          nil,
					"full_purl":                 nil,
					"fixed_in":                  []string{},
					"release_name":              aggRelease.ReleaseName,
					"release_version":           aggRelease.LatestVersion,
					"version_count":             aggRelease.VersionCount,
					"content_sha":               aggRelease.ContentSha,
					"project_type":              aggRelease.ProjectType,
					"openssf_scorecard_score":   aggRelease.OpenSSFScorecardScore,
					"dependency_count":          aggRelease.DependencyCount,
					"synced_endpoint_count":     aggRelease.SyncedEndpointCount,
					"vulnerability_count":       aggRelease.VulnerabilityCount,
					"vulnerability_count_delta": aggRelease.VulnerabilityCountDelta,
					"is_latest":                 aggRelease.IsLatest,
				})
			}
		}
	}

	return results, nil
}

// Helper function to convert generic map structure to models.Affected
func convertToModelsAffected(allAffected []map[string]interface{}) []models.Affected {
	var result []models.Affected
	for _, affectedMap := range allAffected {
		bytes, err := json.Marshal(affectedMap)
		if err != nil {
			continue
		}
		var affected models.Affected
		if err := json.Unmarshal(bytes, &affected); err == nil {
			result = append(result, affected)
		}
	}
	return result
}

// ResolveOrgAggregatedReleases aggregates release data by organization.
// Also merges in any system_tracked_repos entries whose owner has no release
// records yet — these appear as pending cards in the UI.
func ResolveOrgAggregatedReleases(db database.DBConnection, severity string, username string) ([]interface{}, error) {
	ctx := context.Background()
	severityScore := util.GetSeverityScore(severity)

	userOrgs := []string{}

	if username != "" {
		userQuery := `FOR u IN users FILTER u.username == @username LIMIT 1 RETURN u.orgs`
		cursor, err := db.Database.Query(ctx, userQuery, &arangodb.QueryOptions{
			BindVars: map[string]interface{}{"username": username},
		})
		if err == nil {
			defer cursor.Close()
			if cursor.HasMore() {
				var orgs []string
				_, readErr := cursor.ReadDocument(ctx, &orgs)
				if readErr == nil && orgs != nil {
					userOrgs = orgs
				}
			}
		}
	}

	query := `
		LET severityThreshold = @severityScore
		LET userOrgs = @user_orgs

		// Built once, reused by every release row below — replaces a per-row
		// join to endpoint (20,098 indexed lookups in profiling) with an
		// in-memory map lookup.
		LET ep_map = MERGE(FOR e IN endpoint RETURN { [e.name]: e.endpoint_type })

		FOR r IN release
			FILTER r.is_latest == true
			FILTER r.is_public == true OR (LENGTH(userOrgs) == 0 OR r.org IN userOrgs)

			LET latest = r

			LET total_versions = LENGTH(FOR v IN release FILTER v.name == latest.name RETURN 1)

			LET previous = (
				FOR v IN release
					FILTER v.name == latest.name AND v._key != latest._key
					SORT v.version_major DESC,
						 v.version_minor DESC,
						 v.version_patch DESC,
						 v.version_prerelease ASC,
						 v.version DESC
					LIMIT 1
					RETURN v
			)[0]

			LET sbomData = FIRST(
				FOR s IN 1..1 OUTBOUND latest release2sbom
					LIMIT 1
					RETURN s._id
			)

			LET dependency_count = sbomData != null
				? LENGTH(
					FOR edge IN sbom2purl
						FILTER edge._from == sbomData
						COLLECT fullPurl = edge.full_purl
						RETURN 1
				)
				: 0

			// Single sync scan feeds both synced_endpoint_names and
			// endpoint_type_counts below — was two separate identically-
			// filtered scans (one of which also re-joined to endpoint per row).
			LET synced_endpoint_names = (
				FOR s IN sync
					FILTER s.release_name == latest.name AND s.release_version == latest.version
					RETURN s.endpoint_name
			)

			// Per-type endpoint counts for org card badges, derived from
			// synced_endpoint_names via ep_map instead of a second sync scan
			// joined to endpoint. FILTER HAS(...) preserves the original
			// inner-join semantics: an endpoint_name with no matching
			// endpoint document contributes nothing (not counted as
			// "unknown" — that fallback is only for a document that exists
			// but has a null/empty endpoint_type).
			LET endpoint_type_counts = (
				FOR epName IN synced_endpoint_names
					FILTER HAS(ep_map, epName)
					LET ep_type = (ep_map[epName] != null AND ep_map[epName] != "" ? ep_map[epName] : "unknown")
					COLLECT label = ep_type WITH COUNT INTO type_count
					RETURN { label, count: type_count }
			)

			LET cveMatches = (
				FOR e IN release2cve OPTIONS { indexHint: "idx_release2cve_from_cover" }
					FILTER e._from == latest._id
					FILTER severityThreshold == 0.0 OR e.cvss_base_score >= severityThreshold
					RETURN {
						cveId: e.cve_id,
						package: e.package_purl,
						severity: e.severity_rating,
						score: e.cvss_base_score
					}
			)

			LET uniqueMatches = (
				FOR m IN cveMatches
					COLLECT cveId = m.cveId, package = m.package, severity = m.severity
					RETURN { cveId, package, severity }
			)

			LET sev = FIRST(
				FOR m IN uniqueMatches
					COLLECT AGGREGATE c = SUM(m.severity == "CRITICAL" ? 1 : 0),
					                  h = SUM(m.severity == "HIGH" ? 1 : 0),
					                  md = SUM(m.severity == "MEDIUM" ? 1 : 0),
					                  l = SUM(m.severity == "LOW" ? 1 : 0)
					RETURN { c, h, md, l }
			)

			LET prevVulnCount = previous != null
				? LENGTH(
					FOR e IN release2cve OPTIONS { indexHint: "idx_release2cve_from_cover" }
						FILTER e._from == previous._id
						COLLECT cveId = e.cve_id, package = e.package_purl
						RETURN 1
				)
				: null

			// Vulnerabilities published AFTER this release was built. Needs no
			// endpoint data: a CVE on the latest release's SBOM is open by
			// definition (the fix is publishing a new release), and it is
			// "new" when the CVE's published date is later than the release's
			// builddate. Deduplicated per CVE + package like uniqueMatches.
			LET build_ts = (
				latest.builddate != null AND DATE_TIMESTAMP(latest.builddate) > DATE_TIMESTAMP("2000-01-01")
					? DATE_TIMESTAMP(latest.builddate)
					: null
			)

			LET sinceMatches = build_ts == null ? [] : (
				FOR e IN release2cve
					FILTER e._from == latest._id
					FILTER severityThreshold == 0.0 OR e.cvss_base_score >= severityThreshold
					LET pub = DOCUMENT(e._to).published
					FILTER pub != null AND DATE_TIMESTAMP(pub) > build_ts
					COLLECT cveId = e.cve_id, package = e.package_purl, severity = e.severity_rating
						AGGREGATE pub_ts = MIN(DATE_TIMESTAMP(pub))
					RETURN { cveId, package, severity, pub_ts }
			)

			LET since_sev = FIRST(
				FOR m IN sinceMatches
					COLLECT AGGREGATE c = SUM(m.severity == "CRITICAL" ? 1 : 0),
					                  h = SUM(m.severity == "HIGH" ? 1 : 0),
					                  md = SUM(m.severity == "MEDIUM" ? 1 : 0),
					                  l = SUM(m.severity == "LOW" ? 1 : 0)
					RETURN { c, h, md, l }
			)

			LET row = {
				total_versions,
				dependency_count,
				synced_endpoint_names,
				endpoint_type_counts,
				vulnerability_count: LENGTH(uniqueMatches),
				vulnerability_count_delta: prevVulnCount != null ? (LENGTH(uniqueMatches) - prevVulnCount) : null,
				max_severity: LENGTH(cveMatches) > 0 ? MAX(cveMatches[*].score) : 0,
				scorecard_score: latest.openssf_scorecard_score,
				critical_count: sev.c || 0,
				high_count: sev.h || 0,
				medium_count: sev.md || 0,
				low_count: sev.l || 0,
				build_ts: build_ts,
				since_total: LENGTH(sinceMatches),
				since_critical: since_sev.c || 0,
				since_high: since_sev.h || 0,
				since_medium: since_sev.md || 0,
				since_low: since_sev.l || 0,
				since_oldest_ts: LENGTH(sinceMatches) > 0 ? MIN(sinceMatches[*].pub_ts) : null
			}

			COLLECT org2 = latest.org INTO rows = row

			LET validScores = (
				FOR r IN rows
					FILTER r.scorecard_score != null AND r.scorecard_score > 0
					RETURN r.scorecard_score
			)

			RETURN {
				org_name: org2,
				total_releases: LENGTH(rows),
				total_versions: SUM(rows[*].total_versions),
				total_vulnerabilities: SUM(rows[*].vulnerability_count),
				critical_count: SUM(rows[*].critical_count),
				high_count: SUM(rows[*].high_count),
				medium_count: SUM(rows[*].medium_count),
				low_count: SUM(rows[*].low_count),
				max_severity_score: MAX(rows[*].max_severity),
				avg_scorecard_score: LENGTH(validScores) > 0 ? AVG(validScores) : null,
				total_dependencies: SUM(rows[*].dependency_count),
				synced_endpoint_count: LENGTH(UNIQUE(FLATTEN(rows[*].synced_endpoint_names))),
				vulnerability_count_delta: SUM(rows[*].vulnerability_count_delta),
				// Null when no release has a usable builddate, so the UI can
				// tell "no data" from "zero new vulnerabilities".
				since_publish: LENGTH(rows[* FILTER CURRENT.build_ts != null]) == 0 ? null : {
					new_total: SUM(rows[*].since_total),
					new_critical: SUM(rows[*].since_critical),
					new_high: SUM(rows[*].since_high),
					new_medium: SUM(rows[*].since_medium),
					new_low: SUM(rows[*].since_low),
					last_published: DATE_ISO8601(MAX(rows[*].build_ts)),
					oldest_unresolved_days: MIN(rows[*].since_oldest_ts) == null
						? null
						: DATE_DIFF(MIN(rows[*].since_oldest_ts), DATE_NOW(), "d")
				},
				pending_scan: false,
				// Merge per-type counts across all releases in the org.
				// Sums counts by label so [kubernetes:10, kubernetes:5] → [kubernetes:15].
				endpoint_type_counts: (
					FOR row IN rows
						FOR tc IN row.endpoint_type_counts
							COLLECT label = tc.label AGGREGATE count = SUM(tc.count)
							RETURN { label, count }
				)
			}
	`

	cursor, err := db.Database.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{
			"severityScore": severityScore,
			"user_orgs":     userOrgs,
		},
	})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	var results []interface{}
	scannedOrgs := make(map[string]bool)

	for cursor.HasMore() {
		var result map[string]interface{}
		_, err := cursor.ReadDocument(ctx, &result)
		if err != nil {
			continue
		}
		if orgName, ok := result["org_name"].(string); ok {
			scannedOrgs[orgName] = true
		}
		results = append(results, result)
	}

	// Attach post-deployment exposure. Failure here must not break the page:
	// the UI falls back to the org's open totals when post_deployment is absent.
	if pdByOrg, pdErr := resolveOrgPostDeployment(ctx, db); pdErr == nil {
		for _, r := range results {
			if row, ok := r.(map[string]interface{}); ok {
				if name, ok := row["org_name"].(string); ok {
					if pd, found := pdByOrg[name]; found {
						row["post_deployment"] = pd
					}
				}
			}
		}
	}

	// Find system_tracked_repos owners that have no release records yet.
	pendingQuery := `
		LET system_pending = (
			FOR t IN system_tracked_repos
				FILTER NOT (
					FOR r IN release
						FILTER r.org == t.owner AND r.is_public == true
						LIMIT 1
						RETURN 1
				)[0]
				RETURN { owner: t.owner, provider: t.provider }
		)
		LET org_pending = (
			FOR o IN orgs
				FILTER LENGTH(o.tracked_repos) > 0
				FILTER NOT (
					FOR r IN release
						FILTER r.org == o.name
						LIMIT 1
						RETURN 1
				)[0]
				RETURN { owner: o.name, provider: o.tracked_repos[0].provider }
		)
		FOR p IN APPEND(system_pending, org_pending)
			COLLECT owner = p.owner, provider = p.provider
			RETURN { owner, provider }
	`

	pendingCursor, err := db.Database.Query(ctx, pendingQuery, nil)
	if err == nil {
		defer pendingCursor.Close()
		for pendingCursor.HasMore() {
			var row struct {
				Owner    string `json:"owner"`
				Provider string `json:"provider"`
			}
			if _, err := pendingCursor.ReadDocument(ctx, &row); err != nil {
				continue
			}
			if scannedOrgs[row.Owner] {
				continue
			}

			// Add this line to mark pending orgs as seen
			scannedOrgs[row.Owner] = true

			results = append(results, map[string]interface{}{
				"org_name":                  row.Owner,
				"total_releases":            0,
				"total_versions":            0,
				"total_vulnerabilities":     0,
				"critical_count":            0,
				"high_count":                0,
				"medium_count":              0,
				"low_count":                 0,
				"max_severity_score":        nil,
				"avg_scorecard_score":       nil,
				"total_dependencies":        0,
				"synced_endpoint_count":     0,
				"vulnerability_count_delta": nil,
				"pending_scan":              true,
				"endpoint_type_counts":      []interface{}{},
			})
		}
	}

	// ========================================================================
	// NEW CODE: Fill the gap for empty orgs that have no releases or pending scans
	// ========================================================================
	for _, orgName := range userOrgs {
		if !scannedOrgs[orgName] {
			scannedOrgs[orgName] = true

			results = append(results, map[string]interface{}{
				"org_name":                  orgName,
				"total_releases":            0,
				"total_versions":            0,
				"total_vulnerabilities":     0,
				"critical_count":            0,
				"high_count":                0,
				"medium_count":              0,
				"low_count":                 0,
				"max_severity_score":        nil,
				"avg_scorecard_score":       nil,
				"total_dependencies":        0,
				"synced_endpoint_count":     0,
				"vulnerability_count_delta": nil,
				"pending_scan":              false,
				"endpoint_type_counts":      []interface{}{},
			})
		}
	}

	return results, nil
}

// resolveOrgPostDeployment returns per-org post-deployment exposure: open
// vulnerabilities (cve_lifecycle.disclosed_after_deployment) on the latest
// version synced to each endpoint, using the same definition as the dashboard.
// Orgs with no synced deployments are omitted. known_exploited and
// fixes_available have no data source yet and are returned as nil.
func resolveOrgPostDeployment(ctx context.Context, db database.DBConnection) (map[string]map[string]interface{}, error) {
	query := `
		LET release_org = MERGE(
			FOR r IN release
				FILTER r.org != null
				RETURN { [CONCAT(r.name, "@", r.version)]: r.org }
		)

		LET snaps = (
			FOR s IN sync
				COLLECT release = s.release_name, endpoint = s.endpoint_name
				AGGREGATE latest = MAX(s.synced_at)
				LET version = FIRST(
					FOR s2 IN sync
						FILTER s2.release_name == release
						AND s2.endpoint_name == endpoint
						AND s2.synced_at == latest
						LIMIT 1
						RETURN s2.release_version
				)
				LET org = release_org[CONCAT(release, "@", version)]
				FILTER org != null
				RETURN { org, release, endpoint, version, latest }
		)

		LET open_new = (
			FOR a IN snaps
				FOR l IN cve_lifecycle
					FILTER l.endpoint_name == a.endpoint
					AND l.release_name == a.release
					AND l.introduced_version == a.version
					FILTER l.endpoint_name != "_release_tracking_"
					FILTER l.is_remediated == false
					FILTER l.disclosed_after_deployment == true
					RETURN {
						org: a.org,
						endpoint: a.endpoint,
						cve_id: l.cve_id,
						package: l.package,
						sev: UPPER(l.severity_rating),
						ts: DATE_TIMESTAMP(l.root_introduced_at != null ? l.root_introduced_at : l.introduced_at)
					}
		)

		// One row per distinct org + CVE + package, so a CVE present on many
		// endpoints is counted once.
		LET uniq = (
			FOR o IN open_new
				COLLECT org = o.org, cve = o.cve_id, pkg = o.package INTO g = o
				RETURN { org, sev: g[0].sev }
		)

		FOR s IN snaps
			COLLECT org = s.org AGGREGATE last_deployment = MAX(s.latest)
			LET u = (FOR x IN uniq FILTER x.org == org RETURN x)
			LET mine = (FOR o IN open_new FILTER o.org == org RETURN o)
			LET oldest = MIN(mine[*].ts)
			RETURN {
				org_name: org,
				new_total: LENGTH(u),
				new_critical: LENGTH(FOR x IN u FILTER x.sev == "CRITICAL" RETURN 1),
				new_high: LENGTH(FOR x IN u FILTER x.sev == "HIGH" RETURN 1),
				new_medium: LENGTH(FOR x IN u FILTER x.sev == "MEDIUM" RETURN 1),
				new_low: LENGTH(FOR x IN u FILTER x.sev == "LOW" RETURN 1),
				known_exploited: null,
				impacted_endpoints: LENGTH(UNIQUE(mine[*].endpoint)),
				fixes_available: null,
				last_deployment: last_deployment,
				oldest_unresolved_days: oldest == null ? null : DATE_DIFF(oldest, DATE_NOW(), "d")
			}
	`

	cursor, err := db.Database.Query(ctx, query, nil)
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	out := make(map[string]map[string]interface{})
	for cursor.HasMore() {
		var row map[string]interface{}
		if _, err := cursor.ReadDocument(ctx, &row); err != nil {
			continue
		}
		if name, ok := row["org_name"].(string); ok {
			delete(row, "org_name")
			out[name] = row
		}
	}
	return out, nil
}

// ResolveReleaseTimeline returns per-version CVE severity counts for a release name.
func ResolveReleaseTimeline(db database.DBConnection, name string) ([]map[string]interface{}, error) {
	ctx := context.Background()

	query := `
		FOR r IN release
			FILTER r.name == @name

			LET syncCount = (
				FOR s IN sync
					FILTER s.release_name == r.name AND s.release_version == r.version
					COLLECT WITH COUNT INTO count
					RETURN count
			)[0]

			LET cveMatches = (
				FOR cve, edge IN 1..1 OUTBOUND r release2cve
					COLLECT cveId = cve.id, pkg = edge.package_purl
					AGGREGATE severityRating = MAX(cve.database_specific.severity_rating)
					RETURN { severity: UPPER(severityRating) }
			)

			LET critical = LENGTH(FOR m IN cveMatches FILTER m.severity == "CRITICAL" RETURN 1)
			LET high     = LENGTH(FOR m IN cveMatches FILTER m.severity == "HIGH"     RETURN 1)
			LET medium   = LENGTH(FOR m IN cveMatches FILTER m.severity == "MEDIUM"   RETURN 1)
			LET low      = LENGTH(FOR m IN cveMatches FILTER m.severity == "LOW"      RETURN 1)

			SORT r.version_major DESC,
			     r.version_minor DESC,
			     r.version_patch DESC,
			     r.version_prerelease ASC,
			     r.version DESC

			RETURN {
				version:        r.version,
				build_date:     r.builddate,
				endpoint_count: syncCount || 0,
				critical_count: critical,
				high_count:     high,
				medium_count:   medium,
				low_count:      low,
				total_cves:     LENGTH(cveMatches),
				content_sha:    r.contentsha
			}
	`

	cursor, err := db.Database.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{
			"name": name,
		},
	})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	type TimelineRow struct {
		Version       string  `json:"version"`
		BuildDate     *string `json:"build_date"`
		EndpointCount int     `json:"endpoint_count"`
		CriticalCount int     `json:"critical_count"`
		HighCount     int     `json:"high_count"`
		MediumCount   int     `json:"medium_count"`
		LowCount      int     `json:"low_count"`
		TotalCves     int     `json:"total_cves"`
		ContentSha    string  `json:"content_sha"`
	}

	var rows []TimelineRow
	for cursor.HasMore() {
		var row TimelineRow
		if _, err := cursor.ReadDocument(ctx, &row); err != nil {
			continue
		}
		rows = append(rows, row)
	}

	results := make([]map[string]interface{}, 0, len(rows))
	for i, row := range rows {
		results = append(results, map[string]interface{}{
			"version":        row.Version,
			"build_date":     row.BuildDate,
			"endpoint_count": row.EndpointCount,
			"critical_count": row.CriticalCount,
			"high_count":     row.HighCount,
			"medium_count":   row.MediumCount,
			"low_count":      row.LowCount,
			"total_cves":     row.TotalCves,
			"content_sha":    row.ContentSha,
			"is_latest":      i == 0,
		})
	}

	return results, nil
}
