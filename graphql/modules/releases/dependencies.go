package releases

import (
	"context"

	"github.com/arangodb/go-driver/v2/arangodb"
	"github.com/graphql-go/graphql"
	"github.com/ortelius/ortelius/v12/database"
	"github.com/ortelius/ortelius/v12/model"
	"github.com/ortelius/ortelius/v12/restapi/modules/auth"
)

var dependencyType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ReleaseDependency",
	Fields: graphql.Fields{
		"name":    &graphql.Field{Type: graphql.String},
		"version": &graphql.Field{Type: graphql.String},
		"chart":   &graphql.Field{Type: graphql.String},
		"image":   &graphql.Field{Type: graphql.String},
		"digest":  &graphql.Field{Type: graphql.String},
		// False when no release has been stored for the image.
		"available": &graphql.Field{Type: graphql.Boolean},
	},
})

// A dependency whose release exists but is neither public nor in one of the
// user's orgs is left out.
const dependenciesQuery = `
FOR d IN @dependencies
    LET visible = (
        FOR r IN release
            FILTER r.name == d.name AND r.version == d.version
            RETURN r.is_public == true OR r.org IN @userOrgs
    )
    FILTER LENGTH(visible) == 0 OR true IN visible
    SORT d.chart, d.name, d.version
    RETURN MERGE(d, { available: LENGTH(visible) > 0 })
`

func dependenciesField(db database.DBConnection) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewList(dependencyType),
		Resolve: func(p graphql.ResolveParams) (interface{}, error) {
			release, ok := p.Source.(model.ProjectRelease)
			if !ok || len(release.Dependencies) == 0 {
				return []map[string]interface{}{}, nil
			}
			ctx := p.Context
			if ctx == nil {
				ctx = context.Background()
			}

			userOrgs := []string{}
			if username, _ := ctx.Value(auth.UserKey).(string); username != "" {
				user, err := auth.LoadUserByUsername(ctx, db, username)
				if err != nil {
					return nil, err
				}
				userOrgs = append(userOrgs, user.Orgs...)
			}

			cursor, err := db.Database.Query(ctx, dependenciesQuery, &arangodb.QueryOptions{
				BindVars: map[string]interface{}{"dependencies": release.Dependencies, "userOrgs": userOrgs},
			})
			if err != nil {
				return nil, err
			}
			defer cursor.Close()

			out := []map[string]interface{}{}
			for cursor.HasMore() {
				var row map[string]interface{}
				if _, err := cursor.ReadDocument(ctx, &row); err != nil {
					return nil, err
				}
				out = append(out, row)
			}
			return out, nil
		},
	}
}
