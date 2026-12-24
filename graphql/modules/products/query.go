package products

import (
	"github.com/graphql-go/graphql"
	"github.com/ortelius/ortelius/v12/database"
)

var releaseType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ProductRelease",
	Fields: graphql.Fields{
		"name":    &graphql.Field{Type: graphql.String},
		"version": &graphql.Field{Type: graphql.String},
		// The version in use: differs from version when that is "@latest".
		"resolved_version": &graphql.Field{Type: graphql.String},
		"org":              &graphql.Field{Type: graphql.String},
		"available":        &graphql.Field{Type: graphql.Boolean},
		"critical":         &graphql.Field{Type: graphql.Int},
		"high":             &graphql.Field{Type: graphql.Int},
		"medium":           &graphql.Field{Type: graphql.Int},
		"low":              &graphql.Field{Type: graphql.Int},
	},
})

var candidateType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ReleaseCandidate",
	Fields: graphql.Fields{
		"name":     &graphql.Field{Type: graphql.String},
		"org":      &graphql.Field{Type: graphql.String},
		"versions": &graphql.Field{Type: graphql.NewList(graphql.String)},
	},
})

var productType = graphql.NewObject(graphql.ObjectConfig{
	Name: "Product",
	Fields: graphql.Fields{
		"key":           &graphql.Field{Type: graphql.String},
		"name":          &graphql.Field{Type: graphql.String},
		"description":   &graphql.Field{Type: graphql.String},
		"release_count": &graphql.Field{Type: graphql.Int},
		"updated_at":    &graphql.Field{Type: graphql.String},
		"releases":      &graphql.Field{Type: graphql.NewList(releaseType)},
	},
})

var suggestedType = graphql.NewObject(graphql.ObjectConfig{
	Name: "SuggestedRelease",
	Fields: graphql.Fields{
		"name":                &graphql.Field{Type: graphql.String},
		"provider":            &graphql.Field{Type: graphql.String},
		"versions":            &graphql.Field{Type: graphql.NewList(graphql.String)},
		"sbom_version":        &graphql.Field{Type: graphql.String},
		"used_by":             &graphql.Field{Type: graphql.NewList(graphql.String)},
		"packages":            &graphql.Field{Type: graphql.NewList(graphql.String)},
		"package_count":       &graphql.Field{Type: graphql.Int},
		"vulnerability_count": &graphql.Field{Type: graphql.Int},
		"critical":            &graphql.Field{Type: graphql.Int},
		"high":                &graphql.Field{Type: graphql.Int},
		"medium":              &graphql.Field{Type: graphql.Int},
		"low":                 &graphql.Field{Type: graphql.Int},
	},
})

var suggestionReportType = graphql.NewObject(graphql.ObjectConfig{
	Name: "ProductSuggestions",
	Fields: graphql.Fields{
		"releases_analyzed":     &graphql.Field{Type: graphql.Int},
		"releases_without_sbom": &graphql.Field{Type: graphql.Int},
		"packages_total":        &graphql.Field{Type: graphql.Int},
		"packages_mapped":       &graphql.Field{Type: graphql.Int},
		"available":             &graphql.Field{Type: graphql.NewList(suggestedType)},
		"not_tracked":           &graphql.Field{Type: graphql.NewList(suggestedType)},
		"not_tracked_total":     &graphql.Field{Type: graphql.Int},
	},
})

func required() *graphql.ArgumentConfig {
	return &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)}
}

func arg(p graphql.ResolveParams, name string) string {
	s, _ := p.Args[name].(string)
	return s
}

// GetQueryFields returns the product queries to be mounted in the root schema.
func GetQueryFields(db database.DBConnection) graphql.Fields {
	return graphql.Fields{
		"myProducts": &graphql.Field{
			Type: graphql.NewList(productType),
			Resolve: func(p graphql.ResolveParams) (interface{}, error) {
				return listProducts(p.Context, db)
			},
		},
		"product": &graphql.Field{
			Type: productType,
			Args: graphql.FieldConfigArgument{"key": required()},
			Resolve: func(p graphql.ResolveParams) (interface{}, error) {
				return getProduct(p.Context, db, arg(p, "key"))
			},
		},
		"productSuggestions": &graphql.Field{
			Type: suggestionReportType,
			Args: graphql.FieldConfigArgument{"key": required()},
			Resolve: func(p graphql.ResolveParams) (interface{}, error) {
				return productSuggestions(p.Context, db, arg(p, "key"))
			},
		},
		"releaseCandidates": &graphql.Field{
			Type: graphql.NewList(candidateType),
			Args: graphql.FieldConfigArgument{"search": required()},
			Resolve: func(p graphql.ResolveParams) (interface{}, error) {
				return releaseCandidates(p.Context, db, arg(p, "search"))
			},
		},
	}
}

// GetMutationFields returns the product mutations to be mounted in the root schema.
func GetMutationFields(db database.DBConnection) graphql.Fields {
	change := func(add bool) *graphql.Field {
		return &graphql.Field{
			Type: productType,
			Args: graphql.FieldConfigArgument{"key": required(), "name": required(), "version": required()},
			Resolve: func(p graphql.ResolveParams) (interface{}, error) {
				return changeRelease(p.Context, db, arg(p, "key"), arg(p, "name"), arg(p, "version"), add)
			},
		}
	}

	return graphql.Fields{
		"createProduct": &graphql.Field{
			Type: productType,
			Args: graphql.FieldConfigArgument{
				"name":        required(),
				"description": &graphql.ArgumentConfig{Type: graphql.String},
			},
			Resolve: func(p graphql.ResolveParams) (interface{}, error) {
				return createProduct(p.Context, db, arg(p, "name"), arg(p, "description"))
			},
		},
		"deleteProduct": &graphql.Field{
			Type: graphql.Boolean,
			Args: graphql.FieldConfigArgument{"key": required()},
			Resolve: func(p graphql.ResolveParams) (interface{}, error) {
				return deleteProduct(p.Context, db, arg(p, "key"))
			},
		},
		"addProductRelease":    change(true),
		"removeProductRelease": change(false),
	}
}
