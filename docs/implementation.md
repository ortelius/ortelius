# Implementation Guide

**Audience:** Backend engineers integrating the Ortelius API, writing GraphQL queries, or contributing to the codebase.

---

## Table of Contents

1. [REST API Reference](#rest-api-reference)
2. [GraphQL Reference](#graphql-reference)
3. [GraphQL Query Examples](#graphql-query-examples)
4. [Kafka Event Schema](#kafka-event-schema)
5. [Database Schema](#database-schema)
6. [PURL Standardization](#purl-standardization)
7. [Version Matching](#version-matching)
8. [CVE Lifecycle Implementation](#cve-lifecycle-implementation)

---

## REST API Reference

Base URL (hosted): `https://app.deployhub.com/api/v1`
Base URL (local): `http://localhost:3000/api/v1`

Authentication: JWT cookie (`auth_token`) set via `POST /auth/login`. Pass as `-b "auth_token=<token>"` in curl or via the `Cookie` header.

### Authentication Endpoints

#### `POST /auth/login`

```json
// Request
{ "username": "alice", "password": "secure-pass" }

// Response 200
// Set-Cookie: auth_token=<jwt>; HttpOnly; SameSite=Lax
{ "message": "Login successful", "username": "alice", "email": "...", "role": "owner", "orgs": ["acme"] }

// Response 401
{ "error": "Invalid credentials" }
```

#### `POST /auth/logout`

Clears the auth cookie. No request body required.

#### `GET /auth/me`

Returns current user info. Works with or without authentication (`OptionalAuth`).

```json
// Response 200 (authenticated)
{ "username": "alice", "email": "...", "role": "owner", "orgs": ["acme"], "github_connected": false }
```

#### `POST /auth/change-password` (RequireAuth)

```json
{ "old_password": "...", "new_password": "..." }
```

#### `POST /auth/refresh`

Refreshes the JWT cookie using the existing cookie. No body required.

#### `GET /auth/status` (Public)

Reports which SSO providers are currently configured so the frontend can conditionally render "Sign in with X" buttons.

```json
// Response 200
{ "google": true, "github": false }
```

#### `POST /auth/forgot-password` (Public)

```json
// Request
{ "email": "alice@acme.com" }

// Response 200
{ "message": "Password reset email sent (not implemented yet)" }
```

> **Note:** This endpoint currently accepts requests and returns success but does not send an email or issue a reset token — the flow is a stub pending implementation.

### GitHub Sign-In & OIDC

These endpoints authenticate a user (login), as distinct from the GitHub *App* installation flow used for repo onboarding (see [GitHub App, Organization & Tracked Repos](#github-app-organization--tracked-repos)).

```text
GET /auth/github/login                  Start GitHub App installation OAuth flow (redirect)
GET /auth/github/callback               GitHub App installation OAuth callback
GET /auth/github-signin/login           Start "Sign in with GitHub" OAuth flow (redirect)
GET /auth/github-signin/callback        "Sign in with GitHub" OAuth callback — sets auth cookie
GET /auth/:provider/login               Start OIDC login for a registered provider (e.g. google, authentik, okta)
GET /auth/:provider/callback            OIDC callback for the given provider — sets auth cookie
```

OIDC providers are registered by name and are provider-agnostic — any spec-compliant OIDC issuer plugs in via environment variables of the form `<PROVIDER>_OIDC_CLIENT_ID`, `<PROVIDER>_OIDC_CLIENT_SECRET`, `<PROVIDER>_OIDC_ISSUER_URL`, `<PROVIDER>_OIDC_REDIRECT_URL`, and optionally `<PROVIDER>_OIDC_ALLOWED_DOMAIN` to restrict logins to a domain. GitHub is handled separately (`github-signin`) because it has no OIDC discovery document; both flows share the same nonce/state/cookie pattern.

### Signup & Invitations

#### `POST /signup` (Public)

Creates a new user and org via the GitOps flow. Requires `RBAC_REPO` or `RBAC_CONFIG_PATH` to be configured.

```json
// Request
{
  "username": "alice",
  "email": "alice@acme.com",
  "first_name": "Alice",
  "last_name": "Smith",
  "organization": "acme-corp"
}

// Response 201
{ "success": true, "message": "Signup request processed. Configuration updated and invitation sent." }

// Response 409 — username/email taken
{ "error": "Username or Email is already in use" }

// Response 409 — org exists
{ "error": "Organization 'acme-corp' already exists. Please contact the organization administrator at alice@acme.com to join." }
```

#### `GET /invitation/:token`

```json
// Response 200
{ "username": "alice", "email": "alice@acme.com", "role": "editor" }

// Response 410 — expired or already accepted
{ "error": "Invitation no longer valid" }
```

#### `POST /invitation/:token/accept`

```json
// Request
{ "password": "newpassword", "password_confirm": "newpassword" }

// Response 200 — sets auth cookie (auto-login)
{ "message": "Account activated. You are now logged in.", "username": "alice" }
```

#### `POST /invitation/:token/resend`

Resends the invitation email and extends expiry by 48 hours. No request body.

### Releases

#### `POST /releases` (OptionalAuth)

Uploads a release with its SBOM. Triggers PURL extraction and CVE linking.

```json
// Request
{
  "name": "acme/payment-service",
  "version": "2.1.0",
  "gitcommit": "abc123def456",
  "org": "acme",
  "projecttype": "docker",
  "dockersha": "sha256:abc...",
  "sbom": {
    "content": {
      "bomFormat": "CycloneDX",
      "specVersion": "1.5",
      "components": [
        {
          "type": "library",
          "name": "lodash",
          "version": "4.17.20",
          "purl": "pkg:npm/lodash@4.17.20"
        }
      ]
    }
  }
}

// Response 201
{ "success": true, "message": "Release and SBOM processed successfully" }

// Response 400 — missing fields
{ "success": false, "message": "Release name, version, and SBOM content are required" }
```

**Content SHA / Deduplication:** The release is deduplicated by `(name, version, contentsha)`. `contentsha` is populated from `gitcommit` for non-docker projects, or `dockersha` for `projecttype: docker`. Re-uploading the same release with an identical contentsha is a no-op. A different contentsha (e.g., a new git commit on the same version tag) creates a new record.

**Org derivation:** If `org` is not set in the request body, it is parsed from the `name` field. `acme/payment-service` → `org=acme`, `shortname=payment-service`. A name with no slash defaults to `org=library`. Always pass `org` explicitly or use the `org/name` convention.

#### `GET /releases/exists?contentsha=<sha>`

Cheap existence check a CI pipeline can call before uploading a full SBOM, to skip redundant work.

```json
// Response 200
{ "exists": true }

// Response 404
{ "exists": false }
```

### Sync

#### `POST /sync` (OptionalAuth)

Records the current deployment state of an endpoint.

```json
// Request
{
  "endpoint_name": "prod-us-east-1",
  "synced_at": "2024-12-01T10:00:00Z",  // optional — defaults to now
  "releases": [
    {
      "release": { "name": "acme/payment-service", "version": "2.1.0" },
      "sbom": null  // optional — include to upload SBOM inline with sync
    }
  ],
  "endpoint": {
    "name": "prod-us-east-1",
    "endpoint_type": "eks",
    "environment": "production",
    "org": "acme"
  }
}

// Response 201
{
  "success": true,
  "message": "Created sync snapshot with 1 releases for endpoint prod-us-east-1",
  "synced_at": "2024-12-01T10:00:00Z",
  "total_synced": 1,
  "created": 0,
  "updated": 1,
  "unchanged": 0,
  "errors": 0,
  "results": [
    { "name": "acme/payment-service", "version": "2.1.0", "status": "updated", "sync_key": "sync_...", "message": "Release processed successfully" }
  ]
}
```

**Result status values:** `created`, `created_with_sbom`, `updated`, `updated_with_sbom`, `unchanged`, `error`

**Partial sync:** Only releases in the `releases` array are swept and resurrected. Releases previously synced to this endpoint but absent from this request are left unchanged.

### GitHub App, Organization & Tracked Repos

The GitHub App integration is separate from GitHub sign-in ([above](#github-sign-in--oidc)): it lets a user with a connected App installation onboard repos and their releases directly from the UI.

```text
GET  /github/repos                        (RequireAuth) List repos accessible via the user's App installation
POST /github/onboard                      (RequireAuth) Import releases + CI-run endpoints for selected repos
GET  /github/search                       Search public repos on GitHub/GitLab by name
GET  /github/repo                         Fetch metadata for a single public repo
```

#### `POST /github/onboard` (RequireAuth)

For each `owner/repo` in the request, fetches releases via the App installation token, creates a `release` document per GitHub release (tag as version), determines `is_public` from repo visibility (drives unauthenticated GraphQL access), and — only when a runtime endpoint is mapped for the repo — creates that `<org>/<endpoint>` endpoint (once) plus a `sync` record for the latest release. Workflow runs do not create endpoints: a CI run is not a deployed runtime.

```json
// Request
{ "repos": ["acme/payment-service", "acme/frontend"] }

// Response 200
{ "message": "Processed 4 items via GitHub App", "errors": [] }
```

#### Organization Endpoints

```text
GET    /orgs/:org/status                        Github/GitLab connection status, tracked/hidden repos (org member)
POST   /orgs/:org/credentials                    Store an encrypted PAT for github|gitlab (RequireRole("owner"))
DELETE /orgs/:org/credentials/:provider          Remove a stored PAT (RequireRole("owner"))
POST   /orgs/:org/tracked-repos                  Track a repo under this org via GitOps commit (RequireRole("owner"))
POST   /orgs/:org/hidden-repos                   Hide a tracked repo from org views without untracking it (RequireRole("owner", "admin"))
```

`GET /orgs/:org/status` never returns raw or encrypted tokens — only booleans (`github_app_connected`, `github_pat_present`, `gitlab_pat_present`) and a derived `github_status` of `app_connected`, `pat_only`, or `not_connected`. Personal access tokens submitted via `POST /orgs/:org/credentials` are encrypted at rest (see `TOKEN_ENCRYPTION_KEY`) and validated immediately after storage, setting `token_status` on the org document.

#### System-Wide Tracked Repos

Distinct from org-scoped tracked repos above, these track public repos globally so any authenticated user can add one:

```text
GET    /tracked-repos                    List all system-tracked public repos with active sync counts
POST   /tracked-repos                    Track a new public repo (any authenticated user)
DELETE /tracked-repos/:key               Untrack a repo
```

```json
// POST /tracked-repos request
{ "provider": "github", "owner": "acme", "name": "payment-service" }

// Response 201
{ "success": true, "message": "now tracking github/acme/payment-service", "provider": "github", "owner": "acme", "name": "payment-service", "added_by": "alice", "added_by_org": "acme", "added_at": "2024-12-01T10:00:00Z" }
```

### Metadata

Simple key-value storage for operational metadata (`OptionalAuth`).

```text
GET /metadata/:key                       Retrieve a value by key
PUT /metadata/:key                       Upsert a value by key
```

```json
// PUT /metadata/last-scan request
{ "value": "2024-12-01T10:00:00Z" }

// Response 200 (both GET and PUT)
{ "key": "last-scan", "value": "2024-12-01T10:00:00Z", "updated_at": "2024-12-01T10:00:00Z" }
```

> **Collision warning:** the `metadata` collection is shared with two other jobs, each using a different document shape. The [`osvdev-job`](https://github.com/ortelius/osvdev-job) CronJob writes one document per OSV ecosystem (key = ecosystem name, e.g. `npm`, `pypi`, `crates.io`) with `last_modified` + `type: "ecosystem_metadata"` (no `value`/`updated_at`). The [`relscanner-job`](https://github.com/ortelius/relscanner-job) CronJob writes a single document at key `relscanner_state` holding its `processed_repos`/`processed_releases` scan-state maps. Avoid using an OSV ecosystem name or `relscanner_state` as a key via this endpoint — writing to either will corrupt that job's state and force expensive reprocessing on its next run.

### User Management (RequireAuth + RequireRole("admin"))

```text
GET    /users/                          List all users
POST   /users/                          Create user directly (bypasses GitOps)
GET    /users/:username                 Get user by username
PUT    /users/:username                 Update email, role, orgs, is_active
DELETE /users/:username                 Delete user
```

### RBAC Management (RequireAuth + RequireRole("admin"))

```text
POST   /rbac/apply/content              Apply YAML config from request body (Content-Type: application/x-yaml)
POST   /rbac/apply/upload               Apply YAML config from multipart file upload
POST   /rbac/apply                      Apply from filesystem path (JSON body: {"file_path": "/etc/ortelius/rbac.yaml"})
POST   /rbac/validate                   Validate YAML without applying
GET    /rbac/config                     Export current config as YAML
GET    /rbac/invitations                List pending (unaccepted) invitations
POST   /rbac/webhook                    Pull latest rbac.yaml from RBAC_REPO and apply
```

---

## GraphQL Reference

**Endpoint:** `POST /api/v1/graphql`

All queries support an `org` argument for filtering. Pass an empty string or omit to return data across all orgs (admin only — non-admin users are automatically scoped by their org memberships via the `orgAggregatedReleases` resolver).

### Full Schema

```graphql
type Query {
  # Releases
  release(name: String!, version: String!): Release
  affectedReleases(severity: Severity!, limit: Int, org: String): [AffectedRelease!]!
  orgAggregatedReleases(severity: Severity!): [OrgAggregatedRelease!]!

  # Vulnerabilities
  vulnerabilities(limit: Int, org: String): [Mitigation!]!

  # Endpoints
  syncedEndpoints(limit: Int, org: String): [SyncedEndpointWithVulns!]!
  endpointDetails(name: String!): EndpointDetails
  criticalHighByEndpoint(org: String): [CriticalHighFinding!]!

  # Dashboard
  dashboardOverview: DashboardOverview
  dashboardSeverity: SeverityDistribution
  dashboardTopRisks(limit: Int, type: String, org: String): [RiskyAsset!]!
  dashboardVulnerabilityTrend(days: Int, org: String): [VulnerabilityTrend!]!
  dashboardGlobalStatus(limit: Int, org: String): DashboardGlobalStatus
  dashboardMTTR(days: Int, org: String): MTTRAnalysis!
}

enum Severity { CRITICAL HIGH MEDIUM LOW NONE }

type Release {
  name: String
  version: String
  project_type: String
  git_commit: String
  git_url: String
  build_date: String
  docker_sha: String
  openssf_scorecard_score: Float
  vulnerabilities: [Vulnerability!]!
  synced_endpoints: [AffectedEndpoint!]!
  synced_endpoint_count: Int
  dependency_count: Int
  sbom: SBOM
  scorecard_result: ScorecardResult
}

type Vulnerability {
  cve_id: String
  summary: String
  details: String
  severity_score: Float
  severity_rating: String
  cvss_v3_score: String
  published: String
  modified: String
  aliases: [String!]
  package: String
  affected_version: String
  full_purl: String
  fixed_in: [String!]
}

type AffectedRelease {
  cve_id: String
  summary: String
  severity_score: Float
  severity_rating: String
  package: String
  affected_version: String
  fixed_in: [String!]
  release_name: String
  release_version: String
  version_count: Int
  openssf_scorecard_score: Float
  dependency_count: Int
  synced_endpoint_count: Int
  vulnerability_count: Int
  vulnerability_count_delta: Int
}

type OrgAggregatedRelease {
  org_name: String
  total_releases: Int
  total_versions: Int
  total_vulnerabilities: Int
  critical_count: Int
  high_count: Int
  medium_count: Int
  low_count: Int
  max_severity_score: Float
  avg_scorecard_score: Float
  total_dependencies: Int
  synced_endpoint_count: Int
  vulnerability_count_delta: Int
}

type SyncedEndpointWithVulns {
  endpoint_name: String
  endpoint_url: String
  endpoint_type: String
  environment: String
  status: String
  last_sync: String
  release_count: Int
  total_vulnerabilities: VulnerabilityCount
  releases: [ReleaseInfo!]
}

type EndpointDetails {
  endpoint_name: String
  endpoint_type: String
  environment: String
  status: String
  last_sync: String
  total_vulnerabilities: VulnerabilityCount
  vulnerability_count_delta: Int
  releases: [EndpointRelease!]
}

# One Critical/High vulnerability on one endpoint (flat row, no per-endpoint follow-up queries)
type CriticalHighFinding {
  endpoint_name: String
  cve_id: String
  package: String
  severity_rating: String
  severity_score: Float
}

type EndpointRelease {
  release_name: String
  release_version: String
  openssf_scorecard_score: Float
  dependency_count: Int
  last_sync: String
  vulnerability_count: Int
  vulnerability_count_delta: Int
  vulnerabilities: [Vulnerability!]
}

type VulnerabilityCount {
  critical: Int
  high: Int
  medium: Int
  low: Int
}

type MTTRAnalysis {
  executive_summary: ExecutiveSummary!
  by_severity: [DetailedSeverityMetrics!]!
  endpoint_impact: EndpointImpactMetrics!
}

type ExecutiveSummary {
  total_new_cves: Int
  total_fixed_cves: Int
  post_deployment_cves: Int
  mttr_all: Float
  mttr_post_deployment: Float
  mean_open_age_all: Float
  mean_open_age_post_deploy: Float
  open_cves_beyond_sla_pct: Float
  oldest_open_critical_days: Float
  backlog_delta: Int
  fixed_within_sla_pct: Float
}

type DetailedSeverityMetrics {
  severity: String
  mttr: Float
  mttr_post_deployment: Float
  fixed_within_sla_pct: Float
  mean_open_age: Float
  mean_open_age_post_deploy: Float
  oldest_open_days: Float
  open_beyond_sla_pct: Float
  open_beyond_sla_count: Int
  new_detected: Int
  remediated: Int
  open_count: Int
  backlog_count: Int
}

type EndpointImpactMetrics {
  affected_endpoints_count: Int
  post_deployment_cves_by_type: [EndpointImpactCount!]
}

type DashboardOverview {
  total_releases: Int
  total_endpoints: Int
  total_cves: Int
}

type SeverityDistribution {
  critical: Int
  high: Int
  medium: Int
  low: Int
}

type RiskyAsset {
  name: String
  version: String
  critical_count: Int
  high_count: Int
  total_vulns: Int
}

type VulnerabilityTrend {
  date: String
  critical: Int
  high: Int
  medium: Int
  low: Int
}

type DashboardGlobalStatus {
  critical: SeverityMetric
  high: SeverityMetric
  medium: SeverityMetric
  low: SeverityMetric
  total_count: Int
  total_delta: Int
  high_risk_backlog: Int
  high_risk_delta: Int
}

type SeverityMetric {
  count: Int
  delta: Int
}

type Mitigation {
  cve_id: String
  summary: String
  severity_score: Float
  severity_rating: String
  package: String
  affected_version: String
  full_purl: String
  fixed_in: [String!]
  affected_releases: Int
  affected_endpoints: Int
}
```

---

## GraphQL Query Examples

### Get vulnerabilities for a specific release

```graphql
query {
  release(name: "acme/payment-service", version: "2.1.0") {
    name
    version
    openssf_scorecard_score
    dependency_count
    vulnerabilities {
      cve_id
      severity_rating
      severity_score
      package
      affected_version
      fixed_in
      summary
    }
    synced_endpoints {
      endpoint_name
      environment
      last_sync
    }
  }
}
```

### List all critical+ vulnerabilities across an org

```graphql
query {
  affectedReleases(severity: CRITICAL, org: "acme") {
    release_name
    release_version
    cve_id
    severity_rating
    severity_score
    package
    affected_version
    fixed_in
    vulnerability_count
    vulnerability_count_delta
    synced_endpoint_count
  }
}
```

### Executive dashboard summary (180-day MTTR)

```graphql
query {
  dashboardMTTR(days: 180, org: "acme") {
    executive_summary {
      total_new_cves
      total_fixed_cves
      post_deployment_cves
      mttr_all
      mttr_post_deployment
      mean_open_age_all
      open_cves_beyond_sla_pct
      backlog_delta
      fixed_within_sla_pct
      oldest_open_critical_days
    }
    by_severity {
      severity
      mttr
      open_count
      open_beyond_sla_pct
      open_beyond_sla_count
      fixed_within_sla_pct
      mean_open_age
    }
    endpoint_impact {
      affected_endpoints_count
      post_deployment_cves_by_type {
        type
        count
      }
    }
  }
}
```

### Vulnerability trend over 90 days

```graphql
query {
  dashboardVulnerabilityTrend(days: 90, org: "acme") {
    date
    critical
    high
    medium
    low
  }
}
```

### Endpoint list with vulnerability counts

```graphql
query {
  syncedEndpoints(org: "acme") {
    endpoint_name
    endpoint_type
    environment
    last_sync
    release_count
    total_vulnerabilities {
      critical
      high
      medium
      low
    }
  }
}
```

### Endpoint detail — all releases and their CVEs

```graphql
query {
  endpointDetails(name: "prod-us-east-1") {
    endpoint_name
    endpoint_type
    environment
    last_sync
    vulnerability_count_delta
    total_vulnerabilities { critical high medium low }
    releases {
      release_name
      release_version
      vulnerability_count
      vulnerability_count_delta
      vulnerabilities {
        cve_id
        severity_rating
        package
        affected_version
        fixed_in
      }
    }
  }
}
```

### Top 10 riskiest releases

```graphql
query {
  dashboardTopRisks(limit: 10, type: "releases", org: "acme") {
    name
    version
    critical_count
    high_count
    total_vulns
  }
}
```

### Org-aggregated view (for multi-org admins)

```graphql
query {
  orgAggregatedReleases(severity: NONE) {
    org_name
    total_releases
    total_vulnerabilities
    critical_count
    high_count
    medium_count
    low_count
    avg_scorecard_score
    synced_endpoint_count
    vulnerability_count_delta
  }
}
```

### Global status with 30-day deltas

```graphql
query {
  dashboardGlobalStatus(org: "acme") {
    critical { count delta }
    high { count delta }
    medium { count delta }
    low { count delta }
    total_count
    total_delta
    high_risk_backlog
    high_risk_delta
  }
}
```

---

## Kafka Event Schema

Topic: `release-events`
Event type: `release.sbom.created`

```json
{
  "event_type": "release.sbom.created",
  "event_id": "550e8400-e29b-41d4-a716-446655440000",
  "event_time": "2023-10-27T10:00:00Z",
  "schema_version": "v1",
  "release": {
    "name": "acme/payment-service",
    "version": "v2.1.0",
    "projecttype": "docker",
    "gitcommit": "af32c1b",
    "dockersha": "sha256:45b34006...77a",
    "is_public": true
  },
  "sbom_ref": {
    "cid": "QmXoypizjW3WknFiJnKLwHCnL72vedxjQkDDP1mXWo6uco",
    "storage_type": "ipfs",
    "content_sha": "e3b0c44298fc1c149afbf4c8996fb924...",
    "uploaded_at": "2023-10-27T09:50:00Z"
  }
}
```

**Required fields:** `event_type`, `event_id`, `event_time`, `release.name`, `release.version`, `sbom_ref.cid`, `sbom_ref.storage_type`

`storage_type` values: `ipfs`, `s3`

The processor fetches the SBOM content by CID via the `SBOMFetcher` interface, then runs the same `ProcessReleaseIngestion` pipeline as `POST /releases`.

> **Implementation status:** The default `SBOMFetcher` (`internal/services.CIDFetcher`) is currently a placeholder that returns an empty component list regardless of `cid` — it does not yet fetch from IPFS or S3. See [`events/Kafka Event Schema.md`](../events/Kafka%20Event%20Schema.md) for full field documentation.

---

## Database Schema

### Collection & Edge Map

The diagram below shows all document collections (rectangles), edge collections (arrows), and the direction of traversal. Hub nodes (`purl`) sit at the centre of the graph — they are the join point between vulnerability data and SBOM data. Materialized edges (`release2cve`) shortcut the full hub traversal for runtime queries.

```mermaid
graph TD
    %% ── Identity & Access ──────────────────────────────────────────
    USERS["👤 users\n─────────────────\nusername · email\npassword_hash\nrole · orgs[]\nis_active · status\nauth_provider"]

    ORGS["🏢 orgs\n─────────────────\nname (lowercase)\ndisplay_name\nmetadata{}"]

    INVITATIONS["✉️ invitations\n─────────────────\ntoken · username\nrole · expires_at\naccepted_at"]

    ROLES["🔑 roles  (unused)\n─────────────────\nname\npermissions[]"]

    %% ── Software Inventory ─────────────────────────────────────────
    RELEASE["📦 release\n─────────────────\nname · version\norg · contentsha\nversion_major/minor/patch\nprojecttype · gitcommit\ndockersha · is_public"]

    SBOM["📄 sbom\n─────────────────\ncontentsha\ncontent (CycloneDX JSON)"]

    PURL["🔵 purl  ◄── HUB\n─────────────────\npurl  (version-free)\ne.g. pkg:npm/lodash"]

    %% ── Vulnerability Data ─────────────────────────────────────────
    CVE["⚠️ cve\n─────────────────\nid · summary\ncvss_base_score\nseverity_rating\naffected[] (OSV ranges)"]

    %% ── Deployment ─────────────────────────────────────────────────
    ENDPOINT["🖥️ endpoint\n─────────────────\nname · org\nendpoint_type\nenvironment"]

    SYNC["🔄 sync\n─────────────────\nrelease_name\nrelease_version\nendpoint_name\nsynced_at"]

    %% ── Lifecycle Tracking ─────────────────────────────────────────
    LIFECYCLE["📊 cve_lifecycle\n─────────────────\ncve_id · endpoint_name\nrelease_name\nintroduced_version\nintroduced_at\nroot_introduced_at\nremediated_at\nis_remediated\ndisclosed_after_deployment"]

    %% ── Metadata ───────────────────────────────────────────────────
    METADATA["🗂️ metadata  (multi-purpose)\n─────────────────\necosystem HWM: _key · last_modified · type\nscan state: _key=relscanner_state\ngeneric KV: _key · value · updated_at"]

    %% ── Edge Collections ────────────────────────────────────────────
    RELEASE  -->|"release2sbom"| SBOM
    SBOM     -->|"sbom2purl\nversion · full_purl\nversion_major/minor/patch"| PURL
    CVE      -->|"cve2purl"| PURL
    RELEASE  -.->|"release2cve  ◄── MATERIALIZED\npackage_purl · package_base\npackage_version"| CVE

    %% ── Deployment edges (logical, stored as fields not graph edges) ─
    RELEASE  -->|"referenced by"| SYNC
    ENDPOINT -->|"referenced by"| SYNC
    SYNC     -->|"drives"| LIFECYCLE
    CVE      -->|"tracked in"| LIFECYCLE

    %% ── Identity relationships (stored as arrays/fields) ────────────
    USERS    -.->|"orgs[] array"| ORGS
    ORGS     -.->|"scopes"| RELEASE
    ORGS     -.->|"scopes"| ENDPOINT
    USERS    -.->|"invited via"| INVITATIONS

    %% ── Styles ──────────────────────────────────────────────────────
    style PURL fill:#4dabf7,stroke:#1971c2,stroke-width:3px,color:#000
    style RELEASE fill:#c8e6c9,stroke:#388e3c,color:#000
    style CVE fill:#ffcdd2,stroke:#c62828,color:#000
    style LIFECYCLE fill:#fff9c4,stroke:#f9a825,color:#000
    style USERS fill:#e1bee7,stroke:#6a1b9a,color:#000
    style ORGS fill:#e1bee7,stroke:#6a1b9a,color:#000
    style SYNC fill:#ffe0b2,stroke:#e65100,color:#000
    style ENDPOINT fill:#ffe0b2,stroke:#e65100,color:#000
    style SBOM fill:#c8e6c9,stroke:#388e3c,color:#000
    style INVITATIONS fill:#e1bee7,stroke:#6a1b9a,color:#000
    style ROLES fill:#e1bee7,stroke:#6a1b9a,color:#000
    style METADATA fill:#f5f5f5,stroke:#9e9e9e,color:#000
```

**Key traversal paths:**

| Goal                            | Path                                                                      |
|---------------------------------|---------------------------------------------------------------------------|
| CVEs for a release (fast)       | `release` →[release2cve]→ `cve`                                           |
| CVEs for a release (full graph) | `release` →[release2sbom]→ `sbom` →[sbom2purl]→ `purl` ←[cve2purl]← `cve` |
| Releases affected by a CVE      | `cve` ←[release2cve]← `release`                                           |
| Packages in an SBOM             | `sbom` →[sbom2purl]→ `purl` (version on edge)                             |
| Active CVEs on an endpoint      | `cve_lifecycle` filtered by `endpoint_name + is_remediated=false`         |
| Latest deployment state         | `sync` grouped by `(endpoint_name, release_name)`, max `synced_at`        |

**Solid arrows** = ArangoDB edge collections (graph traversal).
**Dashed arrows** = logical relationships stored as fields or arrays (filtered in AQL, not traversed as graph edges).

### Document Collections

#### `release`

```json
{
  "_key": "acme-payment-service_2.1.0",
  "name": "acme/payment-service",
  "version": "2.1.0",
  "version_major": 2,
  "version_minor": 1,
  "version_patch": 0,
  "version_prerelease": "",
  "org": "acme",
  "shortname": "payment-service",
  "is_public": false,
  "contentsha": "abc123def456",
  "projecttype": "docker",
  "gitcommit": "abc123def456",
  "dockersha": "sha256:...",
  "openssf_scorecard_score": 8.5,
  "objtype": "ProjectRelease"
}
```

#### `sbom`

```json
{
  "_key": "...",
  "contentsha": "sha256:...",
  "objtype": "SBOM",
  "content": { /* CycloneDX JSON */ }
}
```

#### `purl` (Hub Node — version-free)

```json
{
  "_key": "pkg:npm/lodash",
  "purl": "pkg:npm/lodash",
  "objtype": "PURL"
}
```

#### `cve`

```json
{
  "_key": "CVE-2024-1234",
  "id": "CVE-2024-1234",
  "summary": "Buffer overflow in lodash",
  "published": "2024-11-15T00:00:00Z",
  "database_specific": {
    "cvss_base_score": 9.8,
    "severity_rating": "CRITICAL"
  },
  "affected": [
    {
      "package": { "ecosystem": "npm", "name": "lodash" },
      "ranges": [
        { "type": "SEMVER", "events": [{"introduced": "0"}, {"fixed": "4.17.21"}] }
      ]
    }
  ]
}
```

#### `endpoint`

```json
{
  "_key": "prod-us-east-1",
  "name": "prod-us-east-1",
  "org": "acme",
  "endpoint_type": "eks",
  "environment": "production",
  "is_public": true,
  "objtype": "Endpoint"
}
```

#### `sync`

```json
{
  "_key": "sync_prod-us-east-1_1733011200",
  "release_name": "acme/payment-service",
  "release_version": "2.1.0",
  "release_version_major": 2,
  "release_version_minor": 1,
  "release_version_patch": 0,
  "endpoint_name": "prod-us-east-1",
  "synced_at": "2024-12-01T00:00:00Z",
  "objtype": "Sync"
}
```

#### `cve_lifecycle`

```json
{
  "_key": "...",
  "cve_id": "CVE-2024-1234",
  "endpoint_name": "prod-us-east-1",
  "release_name": "acme/payment-service",
  "introduced_version": "2.1.0",
  "package": "pkg:npm/lodash",
  "severity_rating": "CRITICAL",
  "severity_score": 9.8,
  "introduced_at": "2024-12-01T00:00:00Z",
  "root_introduced_at": "2024-11-01T00:00:00Z",
  "remediated_at": null,
  "is_remediated": false,
  "disclosed_after_deployment": false,
  "objtype": "CVELifecycleEvent"
}
```

#### `users`

```json
{
  "_key": "alice",
  "username": "alice",
  "email": "alice@acme.com",
  "password_hash": "$2a$10$...",
  "role": "owner",
  "orgs": ["acme"],
  "favorite_orgs": ["acme"],
  "is_active": true,
  "status": "active",
  "auth_provider": "local",
  "linked_identities": [],
  "github_installation_id": "",
  "github_token": ""
}
```

#### `invitations`

```json
{
  "token": "tok_abc123",
  "username": "bob",
  "email": "bob@acme.com",
  "role": "editor",
  "expires_at": "2024-12-03T10:00:00Z",
  "accepted_at": null,
  "resend_count": 0,
  "created_at": "2024-12-01T10:00:00Z"
}
```

#### `orgs`

```json
{
  "_key": "acme",
  "name": "acme",
  "display_name": "ACME Corporation",
  "description": "Main enterprise customer",
  "is_public": false,
  "metadata": { "tier": "enterprise" },
  "github_installation_id": "12345678",
  "github_token_enc": "enc:v1:...",
  "gitlab_token_enc": "",
  "token_status": "valid",
  "token_last_validated": "2024-12-01T10:00:00Z",
  "tracked_repos": [
    { "provider": "github", "owner": "acme", "name": "payment-service", "private": true, "added_by": "alice", "added_at": "2024-11-01T10:00:00Z" }
  ],
  "hidden_repos": [],
  "created_at": "2024-01-01T00:00:00Z",
  "updated_at": "2024-12-01T10:00:00Z"
}
```

`github_token_enc` / `gitlab_token_enc` hold encrypted PATs (see [Org-Level Personal Access Tokens](architecture.md#org-level-personal-access-tokens)) and are only present for private repos not covered by the GitHub App installation. `is_public: true` marks an org auto-created for public-repo tracking with no credentials required.

### Edge Collections

#### `sbom2purl`

```json
{
  "_from": "sbom/<key>",
  "_to": "purl/pkg:npm/lodash",
  "version": "4.17.20",
  "full_purl": "pkg:npm/lodash@4.17.20",
  "ecosystem": "npm",
  "version_major": 4,
  "version_minor": 17,
  "version_patch": 20
}
```

#### `cve2purl`

```json
{
  "_from": "cve/CVE-2024-1234",
  "_to": "purl/pkg:npm/lodash"
}
```

#### `release2sbom`

```json
{
  "_from": "release/<key>",
  "_to": "sbom/<key>"
}
```

#### `release2cve` (Materialized)

```json
{
  "_from": "release/<key>",
  "_to": "cve/CVE-2024-1234",
  "type": "static_analysis",
  "package_purl": "pkg:npm/lodash@4.17.20",
  "package_base": "pkg:npm/lodash",
  "package_version": "4.17.20",
  "created_at": "2024-12-01T00:00:00Z"
}
```

### Index Reference

| Collection    | Index Name                         | Fields                                                                              | Unique  |
|---------------|------------------------------------|-------------------------------------------------------------------------------------|---------|
| cve           | package_name                       | affected[*].package.name                                                            | No      |
| cve           | package_purl                       | affected[*].package.purl                                                            | No      |
| cve           | cve_id                             | id                                                                                  | No      |
| sbom          | sbom_contentsha                    | contentsha                                                                          | No      |
| release       | release_contentsha                 | contentsha                                                                          | No      |
| release       | release_org_name_version_order     | org, name, version_major, version_minor, version_patch, version_prerelease, version | No      |
| purl          | purl_idx                           | purl                                                                                | **Yes** |
| users         | users_username                     | username                                                                            | **Yes** |
| users         | users_email                        | email                                                                               | **Yes** |
| invitations   | idx_token                          | token                                                                               | **Yes** |
| invitations   | idx_invitation_username            | username                                                                            | No      |
| invitations   | idx_expires_at                     | expires_at                                                                          | No      |
| cve_lifecycle | lifecycle_cve_id                   | cve_id                                                                              | No      |
| cve_lifecycle | lifecycle_remediated               | is_remediated                                                                       | No      |
| cve_lifecycle | lifecycle_endpoint_release_version | endpoint_name, release_name, introduced_version                                     | No      |
| sync          | sync_endpoint_release              | endpoint_name, release_name                                                         | No      |
| sync          | sync_release_name_version          | release_name, release_version                                                       | No      |

---

## PURL Standardization

All PURL hub keys are generated through a single pipeline in `util.GetStandardBasePURL()`:

1. Parse the full PURL (with version, qualifiers)
2. Normalize the type via `EcosystemToPurlType` mapping
3. Return lowercase base PURL without version, qualifiers, or subpath

**Ecosystem type mapping:**

| OSV Ecosystem | PURL Type |
|---------------|-----------|
| npm           | npm       |
| PyPI          | pypi      |
| Maven         | maven     |
| Go            | golang    |
| NuGet         | nuget     |
| RubyGems      | gem       |
| crates.io     | cargo     |
| Packagist     | composer  |
| Alpine        | apk       |
| Wolfi         | apk       |
| Chainguard    | apk       |
| Debian        | deb       |
| Ubuntu        | deb       |

Wolfi and Chainguard map to `apk` so that CVEs from those OSV ecosystems match `pkg:apk/...` PURLs in SBOMs — without this mapping, Wolfi/Chainguard CVEs would never link.

Always call `util.GetStandardBasePURL()` or `util.GetBasePURLFromComponents()` for hub key generation. Never construct PURL hub keys manually.

---

## Version Matching

`util.IsVersionAffected(version string, affected models.Affected) bool` uses ecosystem-specific parsers:

| Ecosystem  | Parser                                  |
|------------|-----------------------------------------|
| npm        | aquasecurity/go-npm-version             |
| PyPI       | aquasecurity/go-pep440-version          |
| All others | Masterminds/semver with string fallback |

**Critical rules:**

- OSV `"0"` in `introduced` is treated as `0.0.0` (start of time), not the literal string `"0"`
- Both a lower bound (`introduced`) AND an upper bound (`fixed` or `last_affected`) must be present. Ranges with only one boundary return `false` to avoid false positives
- Go stdlib versions with `go` prefix (e.g., `go1.22.2`) have the prefix stripped before semver parsing
- `util.CleanVersion()` strips branch prefixes from version strings (e.g., `main-v12.0.1` → `12.0.1`)

---

## CVE Lifecycle Implementation

### Materialized Edge Creation (`LinkReleaseToExistingCVEs`)

Called at the end of every `ProcessReleaseIngestion`:

1. Delete existing `release2cve` edges for this release
2. Traverse: Release → SBOM → PURL hubs → CVEs (via `cve2purl`)
3. For each candidate, filter by matching `affected.package.purl` against hub PURL
4. Validate with `util.IsVersionAffected(sbomEdgeVersion, matchedAffected)`
5. Deduplicate by `(cve_id, package_base_purl)`
6. Batch-insert `release2cve` edges

#### CVEs that arrive after the release (`LinkCVEsToExistingReleases`)

`release2cve` edges are only built when a release is ingested or synced, so a CVE loaded *afterwards* would never appear on releases that already exist. `POST /api/v1/cve/link` (admin) takes `{"ids": ["GHSA-...", "CVE-..."]}` (CVE `_key`s, max 500) and runs the same match in the other direction: CVE → `cve2purl` → PURL hub ← `sbom2purl` ← SBOM ← `release2sbom` ← release. It uses the same version-range filter and Go validation as `LinkReleaseToExistingCVEs`, and writes the same deterministic-key edges, so it is idempotent. Call it after loading new or updated CVEs. Lifecycle (`cve_lifecycle`) records for releases already synced to an endpoint are only created on the next `POST /sync`.

#### Lazy CVE edges (`LAZY_CVE_EDGES`)

Eagerly writing a `cve2purl` edge for every package of every advisory creates millions of edges for packages no release contains (container-distro advisories alone are over a million records). With `LAZY_CVE_EDGES=true` (default off) the backend builds a package's edges the first time an SBOM references it:

1. `ProcessSBOMComponents` creates the package nodes and `sbom2purl` edges, then calls `EnsureCVEEdgesForPurls`.
2. For each package node without `cve_edges_version == CVEEdgesVersion`, it finds the CVEs through the `cve_affected_base_purl` index (`affected[*].base_purl`), builds the same `cve2purl` edge the loader writes (`buildCVEPurlEdge`: same `_key`, fields, and null version parts for `ECOSYSTEM` ranges), upserts it, and only then sets `cve_edges_version` on the package node.
3. `LinkReleaseToExistingCVEs` runs afterwards unchanged.

Notes:
- **Requires `affected[].base_purl` on the CVE documents**, written by the OSV loader and the repair tool. Without it the lookup finds nothing and the package would be marked as built with no edges, so the step is gated: even with `LAZY_CVE_EDGES=true` it does nothing until the document `metadata/lazy_cve_edges` has `ready: true`. Set it once `base_purl` is backfilled:
  ```aql
  UPSERT { _key: "lazy_cve_edges" }
  INSERT { _key: "lazy_cve_edges", ready: true }
  UPDATE { ready: true }
  IN metadata
  ```
  Packages first referenced before it is set get no lazy edges (and are not marked), so re-link those releases afterwards (`repair --rebuild-release2cve`).
- **Pruning edges:** if you delete `cve2purl` edges for packages that no SBOM references, also clear their `cve_edges_version` marker (`UPDATE h WITH { cve_edges_version: null } IN purl OPTIONS { keepNull: false }`), or they would be treated as built with no edges.
- **Crash safety:** the marker is written last, so an interrupted build is simply redone; edge keys are deterministic, so repeating it is harmless.
- **Races with the loader:** here the package node and its `sbom2purl` edges are written before the CVEs are looked up; the loader writes the CVE first and then looks for packages that have an `sbom2purl` edge. Whichever goes first, one of them writes the edge.
- **Rebuilds:** raising `CVEEdgesVersion` makes every package rebuild its edges the next time an SBOM references it.
- **Cost:** the first SBOM containing a package pays for building its edges once; a very common package can mean thousands of edges.

#### apk version ordering

`isVersionInRange` uses apk ordering (`util/apk_version.go`) for the `Chainguard`, `Wolfi`, `Alpine` and `Alpaquita` ecosystems (the name before any `:`, so `Alpine:v3.19` counts). apk revisions are numeric (`-r9` < `-r10`); semver would order them as text and treat a vulnerable `r9` as already fixed. A version or range boundary that is not a valid apk version falls back to the generic comparison.

### Sweep and Resurrect (`SupersedeAllActiveCVEs` + `CreateOrUpdateLifecycleRecord`)

Called for each release during `POST /sync`:

**Sweep:**

```aql
FOR doc IN cve_lifecycle
  FILTER doc.endpoint_name == @endpoint_name
  FILTER doc.release_name == @release_name
  FILTER doc.is_remediated == false
  UPDATE doc WITH {
    is_remediated: true,
    remediated_at: @superseded_at,
    remediation_status: "Superseded"
  } IN cve_lifecycle
```

**Resurrect:**
For each CVE in the new version, `CreateOrUpdateLifecycleRecord` checks if the exact `(cve_id, package, release_name, endpoint_name, introduced_version)` record already exists:

- If it does, clear `is_remediated` and `remediated_at` (resurrection)
- If it doesn't, create a new record and inherit `root_introduced_at` from the previous version's record if the same CVE was present there

### `root_introduced_at` Lookup

```aql
LET prev_version = (
  FOR s IN sync
    FILTER s.release_name == @release_name AND s.endpoint_name == @endpoint_name
    AND DATE_TIMESTAMP(s.synced_at) < DATE_TIMESTAMP(@now)
    SORT s.synced_at DESC LIMIT 1 RETURN s.release_version
)[0]

FOR r IN cve_lifecycle
  FILTER r.cve_id == @cve_id AND r.package == @package
  AND r.release_name == @release_name AND r.endpoint_name == @endpoint_name
  AND r.introduced_version == prev_version
  RETURN r.root_introduced_at != null ? r.root_introduced_at : r.introduced_at
```

If no previous version record is found, `root_introduced_at` defaults to the current sync time (`introduced_at`).
