# Post-Release Vulnerability Exposure Report

**Tagline:** *Your software may not change, but your vulnerability exposure does.*

The report shows how newly disclosed vulnerabilities affect software that has
already been published, and how that exposure grows over time with no change to
the release itself.

- Backend: `graphql/modules/exposure/` (GraphQL queries `postReleaseExposure`, `postReleaseExposureOptions`)
- Frontend: `/post-release-exposure` (see the frontend repo)
- Statistics are pure Go in `stats.go`; every calculation has a unit test in `stats_test.go`.

---

## 1. What was reviewed and reused

| Area | Existing piece reused |
|---|---|
| Release publication date | `release.builddate` (set from GitHub `published_at` for GitHub releases) |
| Vulnerability links | `release2cve` materialized edges, read through `idx_release2cve_from_cover` |
| Disclosure date and aliases | `cve.published`, `cve.aliases` (OSV) |
| Severity | `release2cve.severity_rating` pre-computed at ingest |
| "Published after the release" idea | Same rule as `since_publish` in `ResolveOrgAggregatedReleases` (`cve.published > release.builddate`) |
| Access control | `is_public` and `users.orgs` plus `users.favorite_orgs` (the "My Software" list) |
| Ecosystem | purl type of `sbom2purl.full_purl` |
| UI | Top navigation, brand tokens in `globals.css`, `recharts`, `dom-to-image`, `pdfkit` route |

No new external service, collection or index is required for the first version.

---

## 2. Data gaps (identified before implementing the metrics)

| # | Gap | Effect | How the report handles it | Recommended change |
|---|---|---|---|---|
| G1 | **Publication date is `builddate`.** For GitHub releases it is the GitHub publish time. For other sources (CI builds, git tags) it can be the build or ingestion time. `release_source` is declared on the model but is not written by any code in this repo, and the GitHub onboarding path does not set it. | Publication dates for non-GitHub releases may be later than the real publication. That makes exposure look *lower*, never higher. | Releases with no usable date (before year 2000, or in the future) are excluded and counted under *Missing publication date*. Methodology states the source. | Set `release_source` in all ingestion paths; add `published_at` separate from `builddate`; optionally filter on `release_source = github_release`. |
| G2 | **Only OSV is ingested; NVD is not.** The original public disclosure date of a CVE is the NVD publication. OSV `published` is when the advisory was published in OSV. | A disclosure date can be later than the true original. Exposure is therefore slightly **under**-counted for some CVEs. | Disclosure date is the earliest `published` across the document and all of its aliases (`KnownDisclosure` lookup). Stated as a limitation. | Store `nvd_published` when the CVE record is available; use it as the first choice. |
| G3 | **Missing severity is stored as LOW (0.1).** The architecture doc states CVEs without a CVSS vector are given LOW. | *Unknown* cannot be told from *Low* using `severity_rating` alone. | The query detects an empty `severity[]` on the CVE and reports it as UNKNOWN. | Store `severity_rating: "UNKNOWN"` at ingest. |
| G4 | **No direct/transitive information on `release2cve`.** CycloneDX `dependencies` are not interpreted at ingest. Every matched package is a component in the SBOM, so "is a dependency" is always true. | *Dependency Exposure* and the direct/transitive filter cannot be calculated. | The edge field `scope` (`direct` / `transitive`) is read when present. Without it the metrics show **N/A** and the dependency finding is suppressed. | At ingest, resolve each component against the root `metadata.component` and the `dependencies` graph; write `scope` on `release2cve`; backfill existing edges. |
| G5 | **No upstream fix date.** `cve2purl` stores the fixed *version*, not when that version was published. | *Median days to upstream fix* cannot be calculated. | Reads `release2cve.fixed_at` when present. Otherwise **N/A**. | Look up the publish date of the fixed version from the package registry (or OSV `affected[].ranges` plus registry data) and store `fixed_at`. This needs a registry data source and is the only item that would add an external dependency; it needs a separate decision. |
| G6 | **No "software collection" concept.** | The filter has nothing exact to map to. | The *Software collection* filter uses the Ortelius **organisation** (`release.org`). | Add collections if a different grouping is wanted. |
| G7 | **No history of when a release was first scanned.** `release2cve` is current state, rebuilt whenever the SBOM or CVE data changes. | Disclosure dates are real, so exposure timing is correct, but *when Ortelius learned of it* is not. | Not needed. All timing uses disclosure date against publication date. | None. |
| G8 | **Ecosystem is per package, not per project.** A project can have components from several ecosystems. | The *Package Ecosystem* column can be ambiguous. | The most common purl type in the release's SBOM is used. Projects without SBOM purls have no ecosystem. | Store `projecttype`/ecosystem on the release at ingest. |
| G9 | **Deployment evidence is separate.** | The report must not claim exposure in production. | Only published releases are analysed. The UI and methodology say so. | None. |

---

## 3. Definitions and calculation rules

**Post-release vulnerability.** A vulnerability whose earliest known public
disclosure is **strictly later** than the release's publication time, that
matches the release's SBOM (version ranges validated at ingest), and that was
disclosed no later than the end of the observation period. Vulnerabilities
already public at publication are never counted.

**One vulnerability, many ids.** OSV publishes the same issue as `GHSA-…`,
`PYSEC-…`, `GO-…` and `CVE-…`. They are merged into one canonical id: the CVE id
when any id or alias is a CVE, otherwise the document id. The merged record uses
the **earliest** disclosure date and the **highest** known severity.

**Unique CVEs vs associations.** *Unique CVEs* counts each canonical
vulnerability once for the whole report. A *release-CVE association* counts each
`(release, canonical CVE)` pair once. Associations are used only for
*New CVEs per 100 release-months*.

**Reporting period.** The period end is capped at "now" and is also the end of
observation, so a CVE disclosed after a custom period end is not counted.

**Two lenses** (stated in the report's Methodology):

| Lens | Question | Used for |
|---|---|---|
| Disclosure | Which vulnerabilities were disclosed in the period against already-published releases? | Executive cards, rates, weekly/monthly chart, project table |
| Publication cohort | Of releases published in the period, how soon was each first hit? | Time to first CVE, exposure curve, time-to-first distribution, impacted-within-N-days |

**Exposure curve.** Kaplan-Meier cumulative incidence `1 − S(t)` with the first
post-release vulnerability as the event. A release not yet observed for *t* days
is censored at its age: it is not counted as impacted and not as safe. Each point
also reports the plain share among releases observed for at least *t* days and
the at-risk count. Points with fewer than the minimum sample (default 10) are
**N/A**, so with the default 12-month window the 365-day point is usually N/A
(no cohort release is a year old yet); widen the period to see it.

**Median days to first CVE** uses impacted releases only. It is biased low for
young cohorts and says so in its tooltip.

**Never zero for missing data.** A metric that cannot be calculated is `null`
in the API and **N/A** in the UI. A true zero (for example, 0% impacted) is shown
as 0.

**Key findings** are text templates filled from the computed report. A finding is
not produced when its value is N/A or its sample is below the minimum.

---

## 4. API

```graphql
query {
  postReleaseExposure(
    period: "12m"            # 30d | 90d | 6m | 12m | custom
    start: "2025-01-01"      # custom only
    end: "2025-12-31"        # custom only
    project: ""              # exact release name
    org: ""                  # software collection (organisation)
    ecosystem: ""            # purl type, e.g. npm
    severities: ["CRITICAL", "HIGH"]
    mine: false              # true = My Software
    dependency: "all"        # all | direct | transitive
    includeAssociations: false   # true only for CSV export
  )
  postReleaseExposureOptions(mine: false)
}
```

Both fields return one JSON document (`ExposureJSON` scalar). One request
returns everything on the page, so changing a filter is one call. Chart
switches (weekly/monthly, severity series) are computed client-side from data
already returned.

### Schema changes

None required. These **optional** edge fields are read when present:

| Collection | Field | Meaning |
|---|---|---|
| `release2cve` | `scope` | `direct` or `transitive` (G4) |
| `release2cve` | `fixed_at` | when an upstream fix was published (G5) |

### Performance

- One AQL pass over `release` (scoped by `is_public` or `org`), reading only
  **post-release** `release2cve` edges per release, not every CVE a release has
  ever had.
- A second query resolves alias disclosure dates by `cve.id` in batches of 2,000.
- Statistics run in Go in O(releases + associations).
- Not yet measured against production data volumes. If the `release` scan
  becomes the bottleneck, add a persistent index on `["is_public", "builddate"]`.

---

## 5. Testing

`go test ./graphql/modules/exposure/` covers: duplicate CVEs across GHSA/CVE ids,
alias disclosure making a CVE pre-existing, strict "later than" boundary,
missing disclosure dates, missing publication dates and SBOMs, N/A versus zero,
severity filtering and UNKNOWN, incomplete observation periods, Kaplan-Meier
with censoring against a hand-worked example, curve monotonicity, minimum-sample
suppression, time-to-first bands, direct/transitive scope, fix timing, period
resolution and period-end censoring, weekly buckets, project rows, and findings
derived from data.

Integration tests against ArangoDB are **not** included; there is no test
database harness in this repo.
