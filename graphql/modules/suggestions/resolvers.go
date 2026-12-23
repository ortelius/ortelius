package suggestions

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/arangodb/go-driver/v2/arangodb"
	"github.com/ortelius/ortelius/v12/database"
)

// A favorite organization is only a bookmark and can be set to any name, so
// releases of organizations the user does not belong to must also be public.
const releaseQuery = `
FOR r IN release
	FILTER r.is_latest == true
	FILTER r.org IN @member OR (r.org IN @monitored AND r.is_public == true)
	LET sbomId = FIRST(FOR e IN release2sbom FILTER e._from == r._id LIMIT 1 RETURN e._to)
	LET sbom = sbomId == null ? null : DOCUMENT(sbomId)
	LET components = (
		FOR c IN (IS_ARRAY(sbom.content.components) ? sbom.content.components : [])
			FILTER c.purl != null
			RETURN { purl: c.purl, refs: IS_ARRAY(c.externalReferences) ? c.externalReferences : [] }
	)
	LET vulns = (
		FOR e IN release2cve
			FILTER e._from == r._id
			RETURN { id: e.cve_id, package: e.package_base, severity: e.severity_rating }
	)
	RETURN { name: r.name, version: r.version, has_sbom: sbom != null, components: components, vulns: vulns }
`

const userQuery = `
FOR u IN users
	FILTER u.username == @username
	LIMIT 1
	RETURN { member: u.orgs || [], monitored: u.favorite_orgs || [] }
`

// The organizations Discover Software lists: those with a public release.
const catalogQuery = `
FOR r IN release
	FILTER r.is_latest == true AND r.is_public == true
	FILTER r.org != null AND r.org != ""
	COLLECT org = r.org
	RETURN org
`

type userOrgs struct {
	Member    []string `json:"member"`
	Monitored []string `json:"monitored"`
}

func query[T any](ctx context.Context, db database.DBConnection, aql string, vars map[string]interface{}) ([]T, error) {
	cursor, err := db.Database.Query(ctx, aql, &arangodb.QueryOptions{BindVars: vars})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	var out []T
	for cursor.HasMore() {
		var row T
		if _, err := cursor.ReadDocument(ctx, &row); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

// ResolveReport builds the report for one signed-in user.
func ResolveReport(ctx context.Context, db database.DBConnection, username string) (interface{}, error) {
	users, err := query[userOrgs](ctx, db, userQuery, map[string]interface{}{"username": username})
	if err != nil {
		return nil, fmt.Errorf("loading organizations: %w", err)
	}
	orgs := userOrgs{Member: []string{}, Monitored: []string{}}
	if len(users) > 0 {
		orgs = users[0]
	}

	var releases []Release
	if len(orgs.Member)+len(orgs.Monitored) > 0 {
		releases, err = query[Release](ctx, db, releaseQuery,
			map[string]interface{}{"member": orgs.Member, "monitored": orgs.Monitored})
		if err != nil {
			return nil, fmt.Errorf("loading SBOMs: %w", err)
		}
	}
	catalog, err := query[string](ctx, db, catalogQuery, nil)
	if err != nil {
		return nil, fmt.Errorf("loading public organizations: %w", err)
	}

	covered := append(append([]string{}, orgs.Member...), orgs.Monitored...)
	raw, err := json.Marshal(Compute(releases, covered, catalog))
	if err != nil {
		return nil, err
	}
	var out interface{}
	return out, json.Unmarshal(raw, &out)
}
