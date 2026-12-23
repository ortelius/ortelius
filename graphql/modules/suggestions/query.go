package suggestions

import (
	"context"
	"fmt"

	"github.com/graphql-go/graphql"
	"github.com/ortelius/ortelius/v12/database"
	"github.com/ortelius/ortelius/v12/graphql/modules/exposure"
	"github.com/ortelius/ortelius/v12/restapi/modules/auth"
)

// GetQueryFields returns the suggestion queries to be mounted in the root schema.
func GetQueryFields(db database.DBConnection) graphql.Fields {
	return graphql.Fields{
		"suggestedOrganizations": &graphql.Field{
			// Reuses the schema's JSON scalar; a second one would need a new name.
			Type:        exposure.JSONScalar,
			Description: "Organizations found in the SBOMs of My Software that are not monitored yet",
			Resolve: func(p graphql.ResolveParams) (interface{}, error) {
				ctx := p.Context
				if ctx == nil {
					ctx = context.Background()
				}
				username, _ := ctx.Value(auth.UserKey).(string)
				if username == "" {
					return nil, fmt.Errorf("authentication required")
				}
				return ResolveReport(ctx, db, username)
			},
		},
	}
}
