// Package products implements user-owned collections of releases spanning organizations.
package products

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/arangodb/go-driver/v2/arangodb"
	"github.com/ortelius/ortelius/v12/database"
	"github.com/ortelius/ortelius/v12/model"
	"github.com/ortelius/ortelius/v12/restapi/modules/auth"
)

// A release is visible when it is public or belongs to one of the user's orgs.
// The rule is applied when a release is added and again on every read, so a
// product stops exposing data once the user loses access.
const listQuery = `
FOR p IN product
	FILTER p.userid == @userid
	SORT LOWER(p.name)
	RETURN {
		key: p._key, name: p.name, description: p.description,
		release_count: LENGTH(p.releases), updated_at: p.updated_at
	}
`

const detailQuery = `
FOR p IN product
	FILTER p._key == @key AND p.userid == @userid
	LIMIT 1
	LET releases = (
		FOR item IN (p.releases || [])
			LET r = FIRST(
				FOR rel IN release
					FILTER rel.name == item.name
					FILTER item.version == @latest OR rel.version == item.version
					FILTER rel.is_public == true OR rel.org IN @userOrgs
					SORT rel.is_latest == true DESC, rel.version_major DESC, rel.version_minor DESC,
						rel.version_patch DESC, rel.builddate DESC, rel.version DESC
					LIMIT 1
					RETURN rel
			)
			LET severities = r == null ? [] : (
				FOR e IN release2cve
					FILTER e._from == r._id
					COLLECT cve = e.cve_id, package = e.package_purl
						AGGREGATE rating = MAX(e.severity_rating)
					RETURN UPPER(rating)
			)
			SORT item.name, item.version
			RETURN {
				name: item.name,
				version: item.version,
				resolved_version: r.version,
				org: r.org,
				available: r != null,
				critical: LENGTH(severities[* FILTER CURRENT == "CRITICAL"]),
				high: LENGTH(severities[* FILTER CURRENT == "HIGH"]),
				medium: LENGTH(severities[* FILTER CURRENT == "MEDIUM"]),
				low: LENGTH(severities[* FILTER CURRENT == "LOW"])
			}
	)
	RETURN {
		key: p._key, name: p.name, description: p.description,
		release_count: LENGTH(releases), updated_at: p.updated_at, releases: releases
	}
`

// One row per release name, so the limit counts releases rather than versions.
// Versions are listed newest first, starting with the one marked is_latest.
const candidateQuery = `
FOR r IN release
	FILTER r.is_public == true OR r.org IN @userOrgs
	FILTER CONTAINS(LOWER(CONCAT(r.name, " ", r.version)), LOWER(@search))
	COLLECT name = r.name, org = r.org, version = r.version
		AGGREGATE latest = MAX(r.is_latest == true ? 1 : 0), major = MAX(r.version_major),
			minor = MAX(r.version_minor), patch = MAX(r.version_patch), built = MAX(r.builddate)
	COLLECT releaseName = name, releaseOrg = org
		INTO rows = { version, latest, major, minor, patch, built }
	SORT releaseName
	LIMIT 50
	LET versions = (
		FOR v IN rows
			SORT v.latest DESC, v.major DESC, v.minor DESC, v.patch DESC, v.built DESC, v.version DESC
			RETURN v.version
	)
	RETURN { name: releaseName, org: releaseOrg, versions: versions }
`

const visibleQuery = `
FOR r IN release
	FILTER r.name == @name
	FILTER @version == @latest OR r.version == @version
	FILTER r.is_public == true OR r.org IN @userOrgs
	LIMIT 1
	RETURN r._key
`

const addQuery = `
FOR p IN product
	FILTER p._key == @key AND p.userid == @userid
	UPDATE p WITH {
		releases: APPEND(
			(FOR x IN (p.releases || []) FILTER x.name != @release.name RETURN x),
			[@release]
		),
		updated_at: @now
	} IN product
	RETURN NEW._key
`

const removeQuery = `
FOR p IN product
	FILTER p._key == @key AND p.userid == @userid
	UPDATE p WITH {
		releases: REMOVE_VALUE(p.releases || [], @release),
		updated_at: @now
	} IN product
	RETURN NEW._key
`

const deleteQuery = `
FOR p IN product
	FILTER p._key == @key AND p.userid == @userid
	REMOVE p IN product
	RETURN OLD._key
`

func currentUser(ctx context.Context, db database.DBConnection) (*model.User, error) {
	var username string
	if ctx != nil {
		username, _ = ctx.Value(auth.UserKey).(string)
	}
	if username == "" {
		return nil, fmt.Errorf("authentication required")
	}
	user, err := auth.LoadUserByUsername(ctx, db, username)
	if err != nil {
		return nil, fmt.Errorf("failed to load user: %w", err)
	}
	if user.Orgs == nil {
		user.Orgs = []string{}
	}
	return user, nil
}

func query[T any](ctx context.Context, db database.DBConnection, aql string, vars map[string]interface{}) ([]T, error) {
	cursor, err := db.Database.Query(ctx, aql, &arangodb.QueryOptions{BindVars: vars})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()

	out := []T{}
	for cursor.HasMore() {
		var item T
		if _, err := cursor.ReadDocument(ctx, &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func listProducts(ctx context.Context, db database.DBConnection) (interface{}, error) {
	user, err := currentUser(ctx, db)
	if err != nil {
		return nil, err
	}
	return query[map[string]interface{}](ctx, db, listQuery, map[string]interface{}{"userid": user.Key})
}

func productDetail(ctx context.Context, db database.DBConnection, user *model.User, key string) (interface{}, error) {
	found, err := query[map[string]interface{}](ctx, db, detailQuery, map[string]interface{}{
		"key": key, "userid": user.Key, "userOrgs": user.Orgs, "latest": model.LatestVersion,
	})
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("product not found")
	}
	return found[0], nil
}

func getProduct(ctx context.Context, db database.DBConnection, key string) (interface{}, error) {
	user, err := currentUser(ctx, db)
	if err != nil {
		return nil, err
	}
	return productDetail(ctx, db, user, key)
}

func releaseCandidates(ctx context.Context, db database.DBConnection, search string) (interface{}, error) {
	user, err := currentUser(ctx, db)
	if err != nil {
		return nil, err
	}
	return query[map[string]interface{}](ctx, db, candidateQuery, map[string]interface{}{
		"search": strings.TrimSpace(search), "userOrgs": user.Orgs,
	})
}

func createProduct(ctx context.Context, db database.DBConnection, name, description string) (interface{}, error) {
	user, err := currentUser(ctx, db)
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	meta, err := db.Collections["product"].CreateDocument(ctx, model.Product{
		UserID:      user.Key,
		Name:        name,
		Description: strings.TrimSpace(description),
		Releases:    []model.ProductRelease{},
		CreatedAt:   now,
		UpdatedAt:   now,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create product: %w", err)
	}
	return productDetail(ctx, db, user, meta.Key)
}

func deleteProduct(ctx context.Context, db database.DBConnection, key string) (interface{}, error) {
	user, err := currentUser(ctx, db)
	if err != nil {
		return nil, err
	}
	removed, err := query[string](ctx, db, deleteQuery, map[string]interface{}{"key": key, "userid": user.Key})
	if err != nil {
		return nil, err
	}
	if len(removed) == 0 {
		return nil, fmt.Errorf("product not found")
	}
	return true, nil
}

// changeRelease adds or removes one release and returns the updated product.
// A product holds one entry per release name, so adding replaces the version.
func changeRelease(ctx context.Context, db database.DBConnection, key, name, version string, add bool) (interface{}, error) {
	user, err := currentUser(ctx, db)
	if err != nil {
		return nil, err
	}

	aql := removeQuery
	if add {
		aql = addQuery
		visible, err := query[string](ctx, db, visibleQuery, map[string]interface{}{
			"name": name, "version": version, "userOrgs": user.Orgs, "latest": model.LatestVersion,
		})
		if err != nil {
			return nil, err
		}
		if len(visible) == 0 {
			return nil, fmt.Errorf("release not found")
		}
	}

	updated, err := query[string](ctx, db, aql, map[string]interface{}{
		"key":     key,
		"userid":  user.Key,
		"release": model.ProductRelease{Name: name, Version: version},
		"now":     time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return nil, err
	}
	if len(updated) == 0 {
		return nil, fmt.Errorf("product not found")
	}
	return productDetail(ctx, db, user, key)
}
