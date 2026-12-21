package exposure

import (
	"github.com/graphql-go/graphql"
	"github.com/ortelius/ortelius/v12/database"
	"github.com/ortelius/ortelius/v12/restapi/modules/auth"
)

// JSONScalar passes an already-built JSON value through GraphQL unchanged. The
// report is a nested document that the UI consumes as a whole, so modelling
// every field as a GraphQL type would only duplicate the Go structs.
var JSONScalar = graphql.NewScalar(graphql.ScalarConfig{
	Name:        "ExposureJSON",
	Description: "Arbitrary JSON value",
	Serialize:   func(value interface{}) interface{} { return value },
})

func usernameFrom(p graphql.ResolveParams) string {
	if p.Context != nil && p.Context.Value(auth.UserKey) != nil {
		if u, ok := p.Context.Value(auth.UserKey).(string); ok {
			return u
		}
	}
	return ""
}

func strArg(p graphql.ResolveParams, name string) string {
	if v, ok := p.Args[name].(string); ok {
		return v
	}
	return ""
}

// GetQueryFields returns the exposure report queries to be mounted in the root schema.
func GetQueryFields(db database.DBConnection) graphql.Fields {
	return graphql.Fields{
		"postReleaseExposure": &graphql.Field{
			Type:        JSONScalar,
			Description: "Post-Release Vulnerability Exposure report (see docs/post-release-exposure.md)",
			Args: graphql.FieldConfigArgument{
				"period":              &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: "12m"},
				"start":               &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
				"end":                 &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
				"project":             &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
				"org":                 &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
				"ecosystem":           &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: ""},
				"severities":          &graphql.ArgumentConfig{Type: graphql.NewList(graphql.String)},
				"mine":                &graphql.ArgumentConfig{Type: graphql.Boolean, DefaultValue: false},
				"dependency":          &graphql.ArgumentConfig{Type: graphql.String, DefaultValue: "all"},
				"includeAssociations": &graphql.ArgumentConfig{Type: graphql.Boolean, DefaultValue: false},
			},
			Resolve: func(p graphql.ResolveParams) (interface{}, error) {
				params := Params{
					Period: strArg(p, "period"), Start: strArg(p, "start"), End: strArg(p, "end"),
					Project: strArg(p, "project"), Org: strArg(p, "org"), Ecosystem: strArg(p, "ecosystem"),
					Dependency: strArg(p, "dependency"), Username: usernameFrom(p),
				}
				params.Mine, _ = p.Args["mine"].(bool)
				params.IncludeAssociations, _ = p.Args["includeAssociations"].(bool)
				if list, ok := p.Args["severities"].([]interface{}); ok {
					for _, v := range list {
						if s, ok := v.(string); ok {
							params.Severities = append(params.Severities, s)
						}
					}
				}
				// "My Software" needs a signed-in user.
				if params.Mine && params.Username == "" {
					params.Mine = false
				}
				return ResolveReport(db, params)
			},
		},
		"postReleaseExposureOptions": &graphql.Field{
			Type: JSONScalar,
			Args: graphql.FieldConfigArgument{
				"mine": &graphql.ArgumentConfig{Type: graphql.Boolean, DefaultValue: false},
			},
			Resolve: func(p graphql.ResolveParams) (interface{}, error) {
				mine, _ := p.Args["mine"].(bool)
				user := usernameFrom(p)
				if mine && user == "" {
					mine = false
				}
				return ResolveOptions(db, mine, user)
			},
		},
	}
}
