// Package dashboard implements the resolvers for dashboard metrics.
// It provides GraphQL resolvers for vulnerability trend analysis, MTTR calculations,
// and dashboard overview statistics using a version-aware snapshot model.
package dashboard

import (
	"context"
	"time"

	"github.com/arangodb/go-driver/v2/arangodb"
	"github.com/ortelius/ortelius/v12/database"
)

// ResolveOverview handles fetching the high-level dashboard metrics.
func ResolveOverview(db database.DBConnection) (interface{}, error) {
	ctx := context.Background()
	query := `
		RETURN {
			total_releases: LENGTH(release),
			total_endpoints: LENGTH(endpoint),
			total_cves: LENGTH(cve)
		}
	`
	cursor, err := db.Database.Query(ctx, query, nil)
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	var result map[string]interface{}
	if cursor.HasMore() {
		_, err = cursor.ReadDocument(ctx, &result)
	}
	return result, err
}

// ResolveSeverityDistribution fetches current breakdown of issues using latest active version snapshots.
func ResolveSeverityDistribution(db database.DBConnection) (interface{}, error) {
	ctx := context.Background()
	query := `
		LET latest_syncs = (
			FOR sync IN sync
				COLLECT 
					endpoint = sync.endpoint_name,
					release = sync.release_name
				AGGREGATE 
					latest_sync_time = MAX(DATE_TIMESTAMP(sync.synced_at))
				
				LET version = (
					FOR s IN sync 
						FILTER s.endpoint_name == endpoint 
						AND s.release_name == release 
						AND DATE_TIMESTAMP(s.synced_at) == latest_sync_time 
						LIMIT 1 
						RETURN s.release_version
				)[0]
				
				RETURN { endpoint, release, version }
		)
		
		LET counts = (
			FOR latest IN latest_syncs
				FOR r IN cve_lifecycle
					FILTER r.endpoint_name == latest.endpoint
					FILTER r.release_name == latest.release
					FILTER r.introduced_version == latest.version
					FILTER r.is_remediated == false
					COLLECT severity = UPPER(r.severity_rating) WITH COUNT INTO count
					RETURN { [LOWER(severity)]: count }
		)
		RETURN MERGE(counts)
	`
	cursor, err := db.Database.Query(ctx, query, nil)
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	var result map[string]int
	if cursor.HasMore() {
		_, err = cursor.ReadDocument(ctx, &result)
	}
	return result, err
}

// ResolveTopRisks fetches the top risky assets based on current active version snapshots.
func ResolveTopRisks(db database.DBConnection, assetType string, limit int, org string) (interface{}, error) {
	ctx := context.Background()
	baseSnapshotAQL := `
		LET latest_syncs = (
			FOR sync IN sync
				COLLECT 
					endpoint = sync.endpoint_name,
					release = sync.release_name
				AGGREGATE 
					latest_sync_time = MAX(DATE_TIMESTAMP(sync.synced_at))
				LET version = (FOR s IN sync FILTER s.endpoint_name == endpoint AND s.release_name == release AND DATE_TIMESTAMP(s.synced_at) == latest_sync_time LIMIT 1 RETURN s.release_version)[0]
				RETURN { endpoint, release, version }
		)`

	var query string
	if assetType == "releases" {
		query = baseSnapshotAQL + `
			FOR latest in latest_syncs
				// Filter by Org
				LET relDoc = (FOR r IN release FILTER r.name == latest.release AND r.version == latest.version LIMIT 1 RETURN r)[0]
				FILTER @org == "" OR relDoc.org == @org

				FOR r IN cve_lifecycle
					FILTER r.endpoint_name == latest.endpoint AND r.release_name == latest.release
					FILTER r.introduced_version == latest.version AND r.is_remediated == false
					COLLECT release = r.release_name, version = r.introduced_version AGGREGATE 
						critical = SUM(UPPER(r.severity_rating) == "CRITICAL" ? 1 : 0),
						high = SUM(UPPER(r.severity_rating) == "HIGH" ? 1 : 0),
						total = COUNT(r)
					SORT critical DESC, high DESC, total DESC
					LIMIT @limit
					RETURN { name: release, version: version, critical_count: critical, high_count: high, total_vulns: total }`
	} else {
		query = baseSnapshotAQL + `
			FOR latest in latest_syncs
				// Filter by Org
				LET relDoc = (FOR r IN release FILTER r.name == latest.release AND r.version == latest.version LIMIT 1 RETURN r)[0]
				FILTER @org == "" OR relDoc.org == @org

				FOR r IN cve_lifecycle
					FILTER r.endpoint_name == latest.endpoint AND r.release_name == latest.release
					FILTER r.introduced_version == latest.version AND r.is_remediated == false
					COLLECT endpoint = r.endpoint_name AGGREGATE 
						critical = SUM(UPPER(r.severity_rating) == "CRITICAL" ? 1 : 0),
						high = SUM(UPPER(r.severity_rating) == "HIGH" ? 1 : 0),
						total = COUNT(r)
					SORT critical DESC, high DESC, total DESC
					LIMIT @limit
					RETURN { name: endpoint, version: "-", critical_count: critical, high_count: high, total_vulns: total }`
	}

	cursor, err := db.Database.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{
			"limit": limit,
			"org":   org,
		},
	})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	var risks []map[string]interface{}
	for cursor.HasMore() {
		var risk map[string]interface{}
		if _, err := cursor.ReadDocument(ctx, &risk); err == nil {
			risks = append(risks, risk)
		}
	}
	return risks, nil
}

// ResolveVulnerabilityTrend returns daily counts using a two-phase approach:
//  1. Compute the latest active (endpoint, release, version) snapshot ONCE and pull all
//     relevant lifecycle events in a single pass — avoiding repeated full-collection scans.
//  2. Aggregate those pre-fetched events per day in AQL, which operates entirely on the
//     in-memory result set rather than hitting the collections again.
//
// This reduces database I/O from O(days × collections) to O(1 × collections).
//
// Perf note (2026-08-31 re-profile): the SORT+COLLECT...INTO g KEEP s version
// above cost MORE than the original (5.3s vs 4.97s) — KEEP s materializes the
// full sync document for every row in every group just to discard all but
// the first, and the mixed asc-group/desc-tiebreak SORT can't be satisfied by
// a single-direction index scan, so it fell back to a real 94k-row sort.
// Fixed by pulling distinct (release_name, endpoint_name) pairs from the
// index alone (no materialize), then fetching only the single latest row per
// pair via a correlated SORT+LIMIT 1 subquery — the one shape the
// sync_endpoint_release_synced index (release_name, endpoint_name, synced_at)
// can satisfy end-to-end: equality on the first two fields, single-direction
// SORT on the third, LIMIT 1 short-circuits after the first index entry.
func ResolveVulnerabilityTrend(db database.DBConnection, days int, org string) ([]map[string]interface{}, error) {
	ctx := context.Background()
	if days <= 0 {
		days = 180
	}
	now := time.Now().UTC()

	query := `
		// ── Org-scoped releases, computed ONCE and reused by both phases below ──
		LET orgReleases = (
			FOR r IN release
				FILTER @org == "" OR r.org == @org
				RETURN { name: r.name, version: r.version }
		)

		// ── PHASE 1a: deployed snapshot lifecycle events (endpoint-based) ────────
		// COLLECT...AGGREGATE MAX is a pure streaming index-only aggregate (no
		// sort, no heap) — cheap even touching every row. The per-group lookup
		// then does a genuine 3-field EQUALITY point-seek against
		// sync_endpoint_release_synced (release_name, endpoint_name, synced_at)
		// instead of SORT+LIMIT 1, which forced a batched constrained-heap scan
		// that read ~95k index entries instead of seeking directly per group.
		LET latest_snapshots = (
			FOR s IN sync
				COLLECT releaseName = s.release_name, endpoint = s.endpoint_name
				AGGREGATE latest_synced = MAX(s.synced_at)
				LET version = FIRST(
					FOR sv IN sync
						FILTER sv.release_name == releaseName
						AND sv.endpoint_name == endpoint
						AND sv.synced_at == latest_synced
						LIMIT 1
						RETURN sv.release_version
				)

				// Org filter applied once here, not repeated per day
				FILTER @org == "" OR { name: releaseName, version } IN orgReleases

				RETURN { endpoint, release: releaseName, version }
		)

		LET sync_lifecycle = (
			FOR active IN latest_snapshots
				FOR r IN cve_lifecycle
					FILTER r.endpoint_name == active.endpoint
					AND r.release_name == active.release
					AND r.introduced_version == active.version
					RETURN {
						severity:       UPPER(r.severity_rating),
						introduced_ts:  DATE_TIMESTAMP(r.introduced_at),
						remediated_ts:  r.remediated_at != null ? DATE_TIMESTAMP(r.remediated_at) : null
					}
		)

		// ── PHASE 1b: sentinel lifecycle events (release-only, no endpoints) ─────
		// Covers projects like curl/jenkins that cut releases but are never deployed
		// through a tracked endpoint. Clock basis is introduced_at (= builddate of
		// the release version), giving correct step-up history as versions are released.

		LET sentinel_lifecycle = (
			FOR r IN cve_lifecycle
				FILTER r.endpoint_name == "_release_tracking_"
				FILTER @org == "" OR { name: r.release_name, version: r.introduced_version } IN orgReleases
				RETURN {
					severity:       UPPER(r.severity_rating),
					introduced_ts:  DATE_TIMESTAMP(r.introduced_at),
					remediated_ts:  r.remediated_at != null ? DATE_TIMESTAMP(r.remediated_at) : null
				}
		)

		// Union both sets — Phase 2 aggregates from the combined in-memory result.
		LET all_lifecycle = APPEND(sync_lifecycle, sentinel_lifecycle)

		// ── PHASE 2: diff-array sweep instead of a per-day re-scan ───────────────
		// Perf note (2026-09-01): the previous version of Phase 2 did
		// FOR r IN all_lifecycle FILTER (...) once PER DAY (181 times), an
		// O(days x events) algorithm invisible at small scale (org-scoped
		// testing: ~9 events, 1,629 total row-evaluations) but dominant at
		// production scale with @org=="" (~16,844 events: 3,008,582 row-
		// evaluations, 6.5s of a 7.48s / 31.4s slow-query-logged run).
		// Fixed by computing each event's open day-range ONCE (introduced_ts
		// <= eod_ts(D) AND (remediated_ts == null OR remediated_ts > eod_ts(D))
		// holds for a single contiguous D range per event), converting each
		// range to a +1/-1 delta pair, then reconstructing all @days+1 daily
		// counts via one cumulative-sum pass per severity — O(events + days)
		// instead of O(events * days). Verified against the original
		// query's output (day-boundary FLOOR/+1 offset math checked for
		// off-by-one) before being committed here; re-verify if this logic
		// is touched again.
		LET now_ts = DATE_TIMESTAMP(DATE_TRUNC(@now, "day"))
		LET eod0 = DATE_TIMESTAMP(DATE_ADD(now_ts, 1, "day"))
		LET MS_PER_DAY = 86400000

		LET ranges = (
			FOR r IN all_lifecycle
				LET d_max_raw = FLOOR((eod0 - r.introduced_ts) / MS_PER_DAY)
				LET d_min_raw = r.remediated_ts == null
					? 0
					: FLOOR((eod0 - r.remediated_ts) / MS_PER_DAY) + 1
				LET d_max = d_max_raw > @days ? @days : d_max_raw
				LET d_min = d_min_raw < 0 ? 0 : d_min_raw
				FILTER d_max >= 0 AND d_min <= @days AND d_min <= d_max
				RETURN { severity: r.severity, d_min, d_max }
		)

		LET deltas = APPEND(
			(FOR r IN ranges RETURN { day: r.d_min, severity: r.severity, delta: 1 }),
			(FOR r IN ranges FILTER r.d_max < @days RETURN { day: r.d_max + 1, severity: r.severity, delta: -1 })
		)

		LET delta_by_day_severity = (
			FOR d IN deltas
				COLLECT day = d.day, severity = d.severity AGGREGATE net = SUM(d.delta)
				RETURN { day, severity, net }
		)

		LET running = (
			FOR sev_val IN ["CRITICAL", "HIGH", "MEDIUM", "LOW"]
				LET day_deltas = (
					FOR day_offset IN 0..@days
						LET net = FIRST(FOR d IN delta_by_day_severity FILTER d.day == day_offset AND d.severity == sev_val RETURN d.net) || 0
						RETURN { day_offset, net }
				)
				LET cumulative = (
					FOR i IN 0..@days
						LET count = SUM(FOR dd IN day_deltas FILTER dd.day_offset <= i RETURN dd.net)
						RETURN { day_offset: i, count }
				)
				RETURN { severity: sev_val, cumulative }
		)

		FOR day_offset IN 0..@days
			LET current_day_ts = DATE_SUBTRACT(now_ts, day_offset, "day")
			RETURN {
				date:     DATE_FORMAT(current_day_ts, "%yyyy-%mm-%dd"),
				critical: FIRST(FOR s IN running FILTER s.severity == "CRITICAL" RETURN FIRST(FOR c IN s.cumulative FILTER c.day_offset == day_offset RETURN c.count)) || 0,
				high:     FIRST(FOR s IN running FILTER s.severity == "HIGH"     RETURN FIRST(FOR c IN s.cumulative FILTER c.day_offset == day_offset RETURN c.count)) || 0,
				medium:   FIRST(FOR s IN running FILTER s.severity == "MEDIUM"   RETURN FIRST(FOR c IN s.cumulative FILTER c.day_offset == day_offset RETURN c.count)) || 0,
				low:      FIRST(FOR s IN running FILTER s.severity == "LOW"      RETURN FIRST(FOR c IN s.cumulative FILTER c.day_offset == day_offset RETURN c.count)) || 0
			}
	`

	cursor, err := db.Database.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{
			"now":  now.Format(time.RFC3339),
			"days": days,
			"org":  org,
		},
	})
	if err != nil {
		return []map[string]interface{}{}, err
	}
	defer cursor.Close()

	var trendData []map[string]interface{}
	for cursor.HasMore() {
		var point map[string]interface{}
		if _, err := cursor.ReadDocument(ctx, &point); err == nil {
			trendData = append(trendData, point)
		}
	}

	// Results come out newest-first (day_offset 0 = today); reverse to chronological order.
	for i, j := 0, len(trendData)-1; i < j; i, j = i+1, j-1 {
		trendData[i], trendData[j] = trendData[j], trendData[i]
	}
	return trendData, nil
}

// ResolveDashboardGlobalStatus calculates aggregated vulnerability counts and deltas.
func ResolveDashboardGlobalStatus(db database.DBConnection, _ int, org string) (map[string]interface{}, error) {
	ctx := context.Background()

	query := `
		// now_ts/window_ts as ISO-8601 UTC strings (DATE_ISO8601 always emits
		// a Z-suffixed string), computed from a single DATE_NOW() read. Kept
		// as strings so sync.synced_at compares string-to-string against the
		// index. synced_at is consistently UTC/Z-suffixed.
		//
		// Perf note (2026-12-04): the previous version range-scanned sync_synced_at
		// for each timestamp (~117k rows per pass) and materialized every document
		// to read endpoint_name/release_name (4.7s). Now: build the distinct
		// (release, endpoint) pairs once, then do one backward seek per pair per
		// timestamp on sync_endpoint_release_synced. Profiled 4.70s -> 0.51s.
		LET now_ts = DATE_ISO8601(DATE_NOW())
		LET window_ts = DATE_ISO8601(DATE_SUBTRACT(DATE_NOW(), @windowDays, "day"))

		// Org-scoped releases, computed ONCE.
		LET orgReleases = (
			FOR r IN release
				FILTER @org == "" OR r.org == @org
				RETURN { name: r.name, version: r.version }
		)

		// Distinct release names from the release name index (small), crossed with
		// endpoints; each pair is verified with an index-only existence probe.
		// COLLECT over the two-field sync index prefix does not use a distinct
		// index scan, so it read all sync index entries.
		LET allNames = (FOR r IN release COLLECT n = r.name RETURN n)
		LET pairs = (
			FOR n IN allNames
				FOR e IN endpoint
					FILTER LENGTH(
						FOR s IN sync OPTIONS { indexHint: "sync_endpoint_release_synced" }
							FILTER s.release_name == n AND s.endpoint_name == e.name
							LIMIT 1
							RETURN 1
					) > 0
					RETURN { rel: n, ep: e.name }
		)

		// Latest sync per pair at or before ts: SORT lists every index field in
		// index order so the optimizer drops the SortNode and LIMIT 1 stops after
		// one index entry. forceIndexHint errors loudly if the index is dropped.
		LET get_active_state = (FOR ts IN [now_ts, window_ts]
			RETURN (
				FOR p IN pairs
					LET latest = FIRST(
						FOR s IN sync OPTIONS { indexHint: "sync_endpoint_release_synced", forceIndexHint: true }
							FILTER s.release_name == p.rel AND s.endpoint_name == p.ep AND s.synced_at <= ts
							SORT s.release_name DESC, s.endpoint_name DESC, s.synced_at DESC
							LIMIT 1
							RETURN { v: s.release_version }
					)
					FILTER latest != null

					// Org filter applied once per pair, not once per raw sync row
					FILTER @org == "" OR { name: p.rel, version: latest.v } IN orgReleases

					// snapshot_ts stays numeric (DATE_TIMESTAMP) for the downstream
					// cve_lifecycle comparisons in previous_cves.
					RETURN { endpoint: p.ep, release: p.rel, version: latest.v, snapshot_ts: DATE_TIMESTAMP(ts) }
			)
		)

		LET current_snapshot = get_active_state[0]
		LET previous_snapshot = get_active_state[1]

		LET current_cves = (
			FOR active IN current_snapshot
				FOR r IN cve_lifecycle
					FILTER r.endpoint_name == active.endpoint 
					AND r.release_name == active.release 
					AND r.introduced_version == active.version
					FILTER r.is_remediated == false
					RETURN r
		)

		LET previous_cves = (
			FOR active IN previous_snapshot
				FOR r IN cve_lifecycle
					FILTER r.endpoint_name == active.endpoint 
					AND r.release_name == active.release 
					AND r.introduced_version == active.version
					FILTER DATE_TIMESTAMP(r.introduced_at) <= active.snapshot_ts
					FILTER (r.remediated_at == null OR DATE_TIMESTAMP(r.remediated_at) > active.snapshot_ts)
					RETURN r
		)

		LET current_results = (FOR r IN current_cves COLLECT sev = LOWER(r.severity_rating) WITH COUNT INTO count RETURN { severity: sev, count })
		LET prev_results = (FOR r IN previous_cves COLLECT sev = LOWER(r.severity_rating) WITH COUNT INTO count RETURN { severity: sev, count })

		LET combined = (
			FOR sev_val IN ["critical", "high", "medium", "low"]
				LET curr = FIRST(FOR r IN current_results FILTER r.severity == sev_val RETURN r.count) || 0
				LET prev = FIRST(FOR r IN prev_results FILTER r.severity == sev_val RETURN r.count) || 0
				RETURN { severity: sev_val, count: curr, delta: curr - prev }
		)

		// Calculate High-Risk Backlog (Critical + High)
		LET critical_count = FIRST(FOR r IN combined FILTER r.severity == "critical" RETURN r.count) || 0
		LET high_count = FIRST(FOR r IN combined FILTER r.severity == "high" RETURN r.count) || 0
		LET high_risk_backlog = critical_count + high_count

		LET critical_delta = FIRST(FOR r IN combined FILTER r.severity == "critical" RETURN r.delta) || 0
		LET high_delta = FIRST(FOR r IN combined FILTER r.severity == "high" RETURN r.delta) || 0
		LET high_risk_delta = critical_delta + high_delta

		RETURN {
			critical: FIRST(FOR r IN combined FILTER r.severity == "critical" RETURN { count: r.count, delta: r.delta }) || { count: 0, delta: 0 },
			high: FIRST(FOR r IN combined FILTER r.severity == "high" RETURN { count: r.count, delta: r.delta }) || { count: 0, delta: 0 },
			medium: FIRST(FOR r IN combined FILTER r.severity == "medium" RETURN { count: r.count, delta: r.delta }) || { count: 0, delta: 0 },
			low: FIRST(FOR r IN combined FILTER r.severity == "low" RETURN { count: r.count, delta: r.delta }) || { count: 0, delta: 0 },
			total_count: SUM(combined[*].count),
			total_delta: SUM(combined[*].delta),
			high_risk_backlog: high_risk_backlog,
			high_risk_delta: high_risk_delta
		}
	`

	cursor, err := db.Database.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{
			"windowDays": 30,
			"org":        org,
		},
	})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	var result map[string]interface{}
	if cursor.HasMore() {
		_, err = cursor.ReadDocument(ctx, &result)
	}
	return result, err
}

// ResolveMTTR calculates comprehensive metrics using root_introduced_at for cross-version duration accuracy.
func ResolveMTTR(db database.DBConnection, days int, org string) (map[string]interface{}, error) {
	ctx := context.Background()
	if days <= 0 {
		days = 180
	}
	cutoffTimestamp := time.Now().AddDate(0, 0, -days).Unix() * 1000

	query := `
		LET sla_def = { 
			"CRITICAL": { "default": 15, "high_risk": 7 }, 
			"HIGH":     { "default": 30, "high_risk": 15 }, 
			"MEDIUM":   { "default": 90, "high_risk": 90 }, 
			"LOW":      { "default": 180, "high_risk": 180 },
			"NONE":     { "default": 365, "high_risk": 365 }
		}

		LET ep_map = MERGE(FOR e IN endpoint RETURN { [e.name]: e.endpoint_type })

		// Org-scoped releases, computed ONCE and reused by latest_snapshots and
		// all_events below — replaces two separate per-row/per-group correlated
		// release lookups that were the dominant cost (~8.4s combined) in profiling.
		LET orgReleases = (
			FOR r IN release
				FILTER @org == "" OR r.org == @org
				RETURN { name: r.name, version: r.version }
		)

		LET latest_snapshots = (
			FOR sync IN sync
				// COLLECT order matches sync_endpoint_release_synced's field order
				// (release_name, endpoint_name, synced_at) so synced_at is covered
				// by the index projection — grouping endpoint-first instead picks
				// the narrower sync_endpoint_release index (no synced_at) and
				// forces a separate 94,820-row materialize to fetch it.
				COLLECT release = sync.release_name, endpoint = sync.endpoint_name
				AGGREGATE latest_synced = MAX(sync.synced_at)
				LET version = FIRST(
					FOR s IN sync
						FILTER s.release_name == release
						AND s.endpoint_name == endpoint
						AND s.synced_at == latest_synced
						LIMIT 1
						RETURN s.release_version
				)

				// Org filter applied once per group (152), not once per raw sync row (94,820)
				FILTER @org == "" OR { name: release, version } IN orgReleases

				RETURN { endpoint, release, version }
		)

		LET current_snapshot_cves = (
			FOR active IN latest_snapshots
				FOR lifecycle IN cve_lifecycle
					FILTER lifecycle.endpoint_name == active.endpoint 
					AND lifecycle.release_name == active.release 
					AND lifecycle.introduced_version == active.version
					// Exclude release-tracking sentinel records from the deployed view.
					FILTER lifecycle.endpoint_name != "_release_tracking_"
					FILTER lifecycle.is_remediated == false
					
					LET ep_type = HAS(ep_map, lifecycle.endpoint_name) ? ep_map[lifecycle.endpoint_name] : "unknown"
					LET is_high_risk = (ep_type == "mission_asset")
					LET sev_key = UPPER(lifecycle.severity_rating)
					LET sla_entry = HAS(sla_def, sev_key) ? sla_def[sev_key] : sla_def["NONE"]
					LET sla_days = is_high_risk ? sla_entry.high_risk : sla_entry.default
					LET discovery_ts = DATE_TIMESTAMP(lifecycle.root_introduced_at != null ? lifecycle.root_introduced_at : lifecycle.introduced_at)
					
					RETURN MERGE(lifecycle, {
						endpoint_type: ep_type,
						sla_days: sla_days,
						open_age: DATE_DIFF(discovery_ts, DATE_NOW(), "d"),
						is_post: (lifecycle.disclosed_after_deployment == true)
					})
		)

		// Release-based open set: does NOT require a sync/endpoint record to exist.
		// This is what powers the "Released" dashboard view for projects (e.g. curl,
		// jenkins) whose maintainers cut releases that are never deployed through
		// any tracked endpoint. Clock basis is identical (root_introduced_at), but
		// membership is keyed off the latest published version of each release
		// instead of the latest synced version on each endpoint.
		LET latest_releases = (
			FOR r IN release
				FILTER r.is_latest == true
				FILTER @org == "" OR r.org == @org
				RETURN { release: r.name, version: r.version }
		)

		LET release_open_cves = (
			FOR active IN latest_releases
				FOR lifecycle IN cve_lifecycle
					FILTER lifecycle.release_name == active.release
					AND lifecycle.introduced_version == active.version
					// Only use records created by the release-tracking ingestion pathway.
					FILTER lifecycle.endpoint_name == "_release_tracking_"
					FILTER lifecycle.is_remediated == false

					LET sev_key = UPPER(lifecycle.severity_rating)
					LET sla_entry = HAS(sla_def, sev_key) ? sla_def[sev_key] : sla_def["NONE"]
					// No endpoint to classify as a mission asset in the release-only
					// view, so always use the standard (non high-risk) SLA target.
					LET sla_days = sla_entry.default
					LET discovery_ts = DATE_TIMESTAMP(lifecycle.root_introduced_at != null ? lifecycle.root_introduced_at : lifecycle.introduced_at)

					RETURN MERGE(lifecycle, {
						sla_days: sla_days,
						open_age: DATE_DIFF(discovery_ts, DATE_NOW(), "d")
					})
		)

		LET all_events = (
			FOR r IN cve_lifecycle
				FILTER r.remediated_at != null

				// Collapse per-historical-version duplicates. Each historical
				// release version gets its own cve_lifecycle document carrying
				// forward every CVE still present in its SBOM (see
				// ProcessReleaseWithoutEndpoint / IngestAllUndeployedReleases).
				// A CVE that persisted unfixed across N historical versions
				// before finally being fixed therefore has N separate
				// documents, not one -- without collapsing them, a single
				// real remediation event gets counted N times here. Grouping
				// by endpoint_name too (not just release_name/cve_id/package)
				// keeps real per-endpoint sync events distinct from each
				// other; it's specifically the shared "_release_tracking_"
				// sentinel endpoint that produces these historical dupes.
				//
				// SORT DESC + COLLECT ... INTO preserves per-group order, so
				// grp[0] is the record from the most recent version this
				// cve/package/endpoint was tracked at -- i.e. whether/when it
				// was ultimately fixed, which is the one that matters for
				// remediated_at/is_remediated. true_introduced_at instead uses
				// the EARLIEST appearance across every version in the group,
				// so the exposure window (days_to_remediate) reflects the
				// real, full duration the vulnerability was present -- not
				// just since whichever version's copy happened to survive
				// longest.
				SORT r.release_name, r.cve_id, r.package, r.endpoint_name, DATE_TIMESTAMP(r.introduced_at) DESC
				COLLECT release_name = r.release_name, cve_id = r.cve_id, package = r.package, endpoint_name = r.endpoint_name
					INTO grp = r
				LET canonical = grp[0]
				FILTER canonical.remediated_at != null
				LET remediated_ts = DATE_TIMESTAMP(canonical.remediated_at)
				LET true_introduced_at = MIN(grp[*].root_introduced_at != null ? grp[*].root_introduced_at : grp[*].introduced_at)

				// Org filter — reuses orgReleases instead of a separate correlated lookup
				FILTER @org == "" OR { name: release_name, version: canonical.introduced_version } IN orgReleases

				LET ep_type = HAS(ep_map, endpoint_name) ? ep_map[endpoint_name] : "unknown"
				LET is_high_risk = (ep_type == "mission_asset")

				LET sev_key = UPPER(canonical.severity_rating)
				LET sla_entry = HAS(sla_def, sev_key) ? sla_def[sev_key] : sla_def["NONE"]
				LET sla_days = is_high_risk ? sla_entry.high_risk : sla_entry.default

				LET discovery_ts = DATE_TIMESTAMP(true_introduced_at)
				LET total_duration = DATE_DIFF(discovery_ts, remediated_ts, "d")

				RETURN MERGE(canonical, {
					endpoint_type: ep_type,
					sla_days: sla_days,
					days_to_remediate: total_duration,
					in_window_fix: (remediated_ts >= @cutoffTimestamp),
					is_post: (canonical.disclosed_after_deployment == true)
				})
		)

		LET severity_groups = (
			FOR severity_val IN ["CRITICAL", "HIGH", "MEDIUM", "LOW"]
				LET fixed_in_window = (FOR g IN all_events FILTER UPPER(g.severity_rating) == severity_val AND g.in_window_fix RETURN g)
				LET count_fixed = LENGTH(fixed_in_window)
				LET sum_mttr = SUM(fixed_in_window[*].days_to_remediate)

				LET fixed_post = (FOR g IN fixed_in_window FILTER g.is_post == true RETURN g)
				LET count_fixed_post = LENGTH(fixed_post)
				LET sum_mttr_post = SUM(fixed_post[*].days_to_remediate)

				LET open_items = (FOR g IN current_snapshot_cves FILTER UPPER(g.severity_rating) == severity_val RETURN g)
				LET count_open = LENGTH(open_items)
				
				LET open_post = (FOR g IN open_items FILTER g.is_post == true RETURN g)
				LET count_open_post = LENGTH(open_post)
				LET sum_open_age_post = SUM(open_post[*].open_age)

				LET open_beyond_sla = LENGTH(FOR g IN open_items FILTER g.open_age > g.sla_days RETURN 1)

				LET open_items_release = (FOR g IN release_open_cves FILTER UPPER(g.severity_rating) == severity_val RETURN g)
				LET count_open_release = LENGTH(open_items_release)
				LET open_beyond_sla_release = LENGTH(FOR g IN open_items_release FILTER g.open_age > g.sla_days RETURN 1)
				
				RETURN {
					severity: severity_val,
					mttr: count_fixed > 0 ? sum_mttr / count_fixed : 0,
					mttr_post_deployment: count_fixed_post > 0 ? sum_mttr_post / count_fixed_post : 0,
					fixed_within_sla_pct: count_fixed > 0 ? (SUM(FOR g IN fixed_in_window FILTER g.days_to_remediate <= g.sla_days RETURN 1) * 100.0 / count_fixed) : 0,
					open_count: count_open,
					backlog_count: count_open,
					mean_open_age: count_open > 0 ? AVG(open_items[*].open_age) : 0,
					mean_open_age_post_deploy: count_open_post > 0 ? sum_open_age_post / count_open_post : 0,
					oldest_open_days: count_open > 0 ? MAX(open_items[*].open_age) : 0,
					open_beyond_sla_pct: count_open > 0 ? (open_beyond_sla * 100.0 / count_open) : 0,
					open_beyond_sla_count: open_beyond_sla,
					new_detected: count_open,
					remediated: count_fixed,
					open_post_count: count_open_post,

					// Release-clocked open metrics — populated regardless of whether
					// any endpoint has synced this release.
					open_count_release: count_open_release,
					mean_open_age_release: count_open_release > 0 ? AVG(open_items_release[*].open_age) : 0,
					oldest_open_days_release: count_open_release > 0 ? MAX(open_items_release[*].open_age) : 0,
					open_beyond_sla_pct_release: count_open_release > 0 ? (open_beyond_sla_release * 100.0 / count_open_release) : 0,
					open_beyond_sla_count_release: open_beyond_sla_release,
					
					_sum_mttr: sum_mttr || 0,
					_sum_mttr_post: sum_mttr_post || 0,
					_count_fixed_post: count_fixed_post,
					_sum_open_age: SUM(open_items[*].open_age) || 0,
					_sum_open_age_post: sum_open_age_post || 0,
					_sum_open_age_release: SUM(open_items_release[*].open_age) || 0,
					_count_fixed_within_sla: SUM(FOR g IN fixed_in_window FILTER g.days_to_remediate <= g.sla_days RETURN 1)
				}
		)

		LET total_fixed = SUM(severity_groups[*].remediated)
		LET total_open = SUM(severity_groups[*].open_count)
		LET total_open_post = SUM(severity_groups[*].open_post_count)
		LET total_fixed_post = SUM(severity_groups[*]._count_fixed_post)
		LET total_open_release = SUM(severity_groups[*].open_count_release)

		LET exec_summary = {
			total_new_cves: SUM(severity_groups[*].new_detected),
			total_fixed_cves: total_fixed,
			post_deployment_cves: total_open_post,
			mttr_all: total_fixed > 0 ? SUM(severity_groups[*]._sum_mttr) / total_fixed : 0,
			mttr_post_deployment: total_fixed_post > 0 ? SUM(severity_groups[*]._sum_mttr_post) / total_fixed_post : 0,
			mean_open_age_all: total_open > 0 ? SUM(severity_groups[*]._sum_open_age) / total_open : 0,
			mean_open_age_post_deploy: total_open_post > 0 ? SUM(severity_groups[*]._sum_open_age_post) / total_open_post : 0,
			open_cves_beyond_sla_pct: total_open > 0 ? (SUM(severity_groups[*].open_beyond_sla_count) * 100.0 / total_open) : 0,
			fixed_within_sla_pct: total_fixed > 0 ? (SUM(severity_groups[*]._count_fixed_within_sla) * 100.0 / total_fixed) : 0,
			oldest_open_critical_days: MAX(FOR g IN severity_groups FILTER g.severity == "CRITICAL" RETURN g.oldest_open_days),
			backlog_delta: SUM(severity_groups[*].new_detected) - total_fixed,

			// Release-clocked equivalents — populated even when no release in the
			// window has ever been synced to a tracked endpoint.
			open_cves_release: total_open_release,
			mean_open_age_release: total_open_release > 0 ? SUM(severity_groups[*]._sum_open_age_release) / total_open_release : 0,
			open_cves_beyond_sla_pct_release: total_open_release > 0 ? (SUM(severity_groups[*].open_beyond_sla_count_release) * 100.0 / total_open_release) : 0,
			oldest_open_critical_days_release: MAX(FOR g IN severity_groups FILTER g.severity == "CRITICAL" RETURN g.oldest_open_days_release),
			backlog_delta_release: SUM(severity_groups[*].new_detected) - total_fixed
		}

		RETURN {
			by_severity: severity_groups,
			executive_summary: exec_summary,
			endpoint_impact: {
				affected_endpoints_count: LENGTH(UNIQUE(FOR e IN current_snapshot_cves RETURN e.endpoint_name)),
				post_deployment_cves_by_type: (FOR e IN current_snapshot_cves FILTER e.is_post == true COLLECT type = e.endpoint_type WITH COUNT INTO count RETURN { type, count })
			},
			release_impact: {
				total_releases_count: LENGTH(latest_releases),
				deployed_releases_count: LENGTH(UNIQUE(latest_snapshots[*].release)),
				undeployed_releases_count: LENGTH(latest_releases) - LENGTH(UNIQUE(latest_snapshots[*].release))
			}
		}
	`

	cursor, err := db.Database.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: map[string]interface{}{"cutoffTimestamp": cutoffTimestamp, "org": org},
	})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	var data map[string]interface{}
	if cursor.HasMore() {
		_, err = cursor.ReadDocument(ctx, &data)
	}

	return data, err
}
