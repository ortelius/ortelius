// Package database - Handles all interaction with ArangoDB
package database

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/arangodb/go-driver/v2/arangodb"
	"github.com/arangodb/go-driver/v2/connection"
	"github.com/cenkalti/backoff"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var logger = InitLogger() // setup the logger

// DBConnection is the structure that defined the database engine and collections
type DBConnection struct {
	Collections map[string]arangodb.Collection
	Database    arangodb.Database
}

// indexConfig defines a struct to hold the index definition
type indexConfig struct {
	Collection string
	IdxName    string
	IdxField   []string // Supported multiple fields for composite indexes
	Unique     bool
	Sparse     bool     // skip documents where the indexed attribute is missing or null
	Stored     []string // storedValues: extra attributes kept in the index so queries can be index-only
}

var initDone = false          // has the data been initialized
var dbConnection DBConnection // database connection definition

// GetEnvDefault is a convenience function for handling env vars
func GetEnvDefault(key, defVal string) string {
	val, ex := os.LookupEnv(key) // get the env var
	if !ex {                     // not found return default
		return defVal
	}
	return val // return value for env var
}

// InitLogger sets up the Zap Logger to log to the console in a human readable format
func InitLogger() *zap.Logger {
	prodConfig := zap.NewProductionConfig()
	prodConfig.Encoding = "console"
	prodConfig.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	prodConfig.EncoderConfig.EncodeDuration = zapcore.StringDurationEncoder
	logger, _ := prodConfig.Build()
	return logger
}

func dbConnectionConfig(endpoint connection.Endpoint, dbuser string, dbpass string) connection.HttpConfiguration {
	return connection.HttpConfiguration{
		Authentication: connection.NewBasicAuth(dbuser, dbpass),
		Endpoint:       endpoint,
		ContentType:    connection.ApplicationJSON,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, // #nosec G402
			},
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 90 * time.Second,
			}).DialContext,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}
}

// InitializeDatabase is the function for connecting to the db engine, creating the database and collections
func InitializeDatabase() DBConnection {
	const initialInterval = 10 * time.Second
	const maxInterval = 2 * time.Minute

	var db arangodb.Database
	var collections map[string]arangodb.Collection
	const databaseName = "vulnmgt"

	ctx := context.Background()

	if initDone {
		return dbConnection
	}

	False := false
	True := true
	dbhost := GetEnvDefault("ARANGO_HOST", "localhost")
	dbport := GetEnvDefault("ARANGO_PORT", "8529")
	dbuser := GetEnvDefault("ARANGO_USER", "root")
	dbpass := GetEnvDefault("ARANGO_PASS", "mypassword")
	dburl := GetEnvDefault("ARANGO_URL", "http://"+dbhost+":"+dbport)

	var client arangodb.Client

	//
	// Database connection with backoff retry
	//

	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = initialInterval
	bo.MaxInterval = maxInterval
	bo.MaxElapsedTime = 0 // Set to 0 for indefinite retries

	err := backoff.RetryNotify(func() error {
		fmt.Println("Attempting to connect to ArangoDB")
		endpoint := connection.NewRoundRobinEndpoints([]string{dburl})
		conn := connection.NewHttpConnection(dbConnectionConfig(endpoint, dbuser, dbpass))

		client = arangodb.NewClient(conn)

		// Ask the version of the server
		versionInfo, err := client.Version(ctx)
		if err != nil {
			return err
		}

		logger.Sugar().Infof("Database has version '%s' and license '%s'\n", versionInfo.Version, versionInfo.License)
		return nil

	}, bo, func(err error, _ time.Duration) {
		fmt.Printf("Retrying connection to ArangoDB: %v\n", err)
	})

	if err != nil {
		logger.Sugar().Fatalf("Backoff Error %v\n", err)
	}

	//
	// Database creation
	//

	exists := false
	dblist, _ := client.Databases(ctx)

	for _, dbinfo := range dblist {
		if dbinfo.Name() == databaseName {
			exists = true
			break
		}
	}

	if exists {
		var options arangodb.GetDatabaseOptions
		if db, err = client.GetDatabase(ctx, databaseName, &options); err != nil {
			logger.Sugar().Fatalf("Failed to get Database: %v", err)
		}
	} else {
		if db, err = client.CreateDatabase(ctx, databaseName, nil); err != nil {
			logger.Sugar().Fatalf("Failed to create Database: %v", err)
		}
	}

	//
	// Collection creation for document storage
	//

	collections = make(map[string]arangodb.Collection)
	collectionNames := []string{"release", "sbom", "purl", "cve", "endpoint", "sync", "metadata", "cve_lifecycle", "users", "invitations", "roles", "orgs", "system_tracked_repos", "product", "release_stats"}

	for _, collectionName := range collectionNames {
		var col arangodb.Collection

		exists, _ = db.CollectionExists(ctx, collectionName)
		if exists {
			var options arangodb.GetCollectionOptions
			if col, err = db.GetCollection(ctx, collectionName, &options); err != nil {
				logger.Sugar().Fatalf("Failed to use collection: %v", err)
			}
		} else {
			if col, err = db.CreateCollectionV2(ctx, collectionName, nil); err != nil {
				logger.Sugar().Fatalf("Failed to create collection: %v", err)
			}
		}

		collections[collectionName] = col
	}

	//
	// Edge collection creation
	//

	edgeCollectionNames := []string{"release2sbom", "sbom2purl", "cve2purl", "release2cve"}

	for _, edgeCollectionName := range edgeCollectionNames {
		var col arangodb.Collection

		exists, _ = db.CollectionExists(ctx, edgeCollectionName)
		if exists {
			var options arangodb.GetCollectionOptions
			if col, err = db.GetCollection(ctx, edgeCollectionName, &options); err != nil {
				logger.Sugar().Fatalf("Failed to use edge collection: %v", err)
			}
		} else {
			edgeType := arangodb.CollectionTypeEdge
			if col, err = db.CreateCollectionV2(ctx, edgeCollectionName, &arangodb.CreateCollectionPropertiesV2{
				Type: &edgeType,
			}); err != nil {
				logger.Sugar().Fatalf("Failed to create edge collection: %v", err)
			}
		}

		collections[edgeCollectionName] = col
	}

	//
	// Index creation for document collections
	//

	idxList := []indexConfig{
		// CVE indexes
		{Collection: "cve", IdxName: "package_name", IdxField: []string{"affected[*].package.name"}, Unique: false},
		{Collection: "cve", IdxName: "package_purl", IdxField: []string{"affected[*].package.purl"}, Unique: false},
		{Collection: "cve", IdxName: "cve_id", IdxField: []string{"id"}, Unique: false},
		// Normalized base purl of each affected entry (written by the OSV loader
		// and the repair tool). Lets the backend find a package's CVEs by index
		// when it builds cve2purl edges lazily (see sbom.EnsureCVEEdgesForPurls).
		// Sparse so documents that do not have the field yet are not indexed.
		{Collection: "cve", IdxName: "cve_affected_base_purl", IdxField: []string{"affected[*].base_purl"}, Unique: false, Sparse: true},

		// SBOM & Release indexes
		{Collection: "sbom", IdxName: "sbom_contentsha", IdxField: []string{"contentsha"}, Unique: false},
		{Collection: "release", IdxName: "release_contentsha", IdxField: []string{"contentsha"}, Unique: false},
		{Collection: "release", IdxName: "release_name", IdxField: []string{"name"}, Unique: false},
		{Collection: "release", IdxName: "release_name_version", IdxField: []string{"name", "version"}, Unique: false},
		{Collection: "release", IdxName: "release_latest_org", IdxField: []string{"is_latest", "org"}, Unique: false},
		{Collection: "release", IdxName: "release_latest_public_org", IdxField: []string{"is_latest", "is_public", "org"}, Unique: false},
		{Collection: "release", IdxName: "release_org_name_version_order",
			IdxField: []string{"org", "name", "version_major", "version_minor", "version_patch", "version_prerelease", "version"}, Unique: false},
		{Collection: "release", IdxName: "release_name_version_order",
			IdxField: []string{"name", "version_major", "version_minor", "version_patch", "version_prerelease", "version"}, Unique: false},

		// PURL unique index
		{Collection: "purl", IdxName: "purl_idx", IdxField: []string{"purl"}, Unique: true},

		// User Management indexes
		{Collection: "users", IdxName: "users_username", IdxField: []string{"username"}, Unique: true},
		{Collection: "users", IdxName: "users_email", IdxField: []string{"email"}, Unique: true},
		{Collection: "invitations", IdxName: "idx_token", IdxField: []string{"token"}, Unique: true},
		{Collection: "invitations", IdxName: "idx_invitation_username", IdxField: []string{"username"}, Unique: false},
		{Collection: "invitations", IdxName: "idx_expires_at", IdxField: []string{"expires_at"}, Unique: false},

		// system_tracked_repos unique constraint
		{Collection: "system_tracked_repos", IdxName: "idx_tracked_repo_key", IdxField: []string{"provider", "owner", "name"}, Unique: true},

		// Product collections are listed per owning user
		{Collection: "product", IdxName: "product_userid", IdxField: []string{"userid"}, Unique: false},

		// CVE Lifecycle indexes
		{Collection: "cve_lifecycle", IdxName: "lifecycle_cve_id", IdxField: []string{"cve_id"}, Unique: false},
		{Collection: "cve_lifecycle", IdxName: "lifecycle_remediated", IdxField: []string{"is_remediated"}, Unique: false},
		// lifecycle_endpoint_release_version was removed: [endpoint_name,
		// release_name, introduced_version] is a strict prefix of
		// lifecycle_release_tracking_sentinel below, which already serves
		// those queries.
		{Collection: "cve_lifecycle", IdxName: "lifecycle_endpoint_release_remediated",
			IdxField: []string{"endpoint_name", "release_name", "is_remediated"}, Unique: false},
		// Supports release_open_cves AQL CTE — filters on the sentinel endpoint
		// used by the release-only ingestion pathway (IngestAllUndeployedReleases).
		{Collection: "cve_lifecycle", IdxName: "lifecycle_release_tracking_sentinel",
			IdxField: []string{"endpoint_name", "release_name", "introduced_version", "is_remediated"}, Unique: false},

		// Sync indexes
		{Collection: "sync", IdxName: "sync_endpoint_release",
			IdxField: []string{"endpoint_name", "release_name"}, Unique: false},
		{Collection: "sync", IdxName: "sync_release_name_version",
			IdxField: []string{"release_name", "release_version"}, Unique: false},
		// Backs the "latest snapshot per (release, endpoint)" lookup in
		// ResolveVulnerabilityTrend (graphql/modules/dashboard/resolvers.go).
		// That query SORTs on exactly this field order so the optimizer can
		// satisfy it from the index instead of materializing+scanning `sync`.
		{Collection: "sync", IdxName: "sync_endpoint_release_synced",
			IdxField: []string{"release_name", "endpoint_name", "synced_at"}, Unique: false},
		// Backs the date-cutoff scan in ResolveDashboardGlobalStatus's
		// get_active_state (graphql/modules/dashboard/resolvers.go) — that
		// query filters the whole sync collection by synced_at with no
		// preceding equality on release_name/endpoint_name, so it needs
		// synced_at as a leading field to range-seek instead of a full scan.
		// Requires synced_at to be a consistently UTC-formatted string
		// (verified: 94,819/94,819 rows Z-suffixed as of 2026-09-01) so a raw
		// comparison sorts identically to true chronological order.
		// The optimizer doesn't pick this on its own -- the query forces it
		// via OPTIONS { indexHint, forceIndexHint: true }. Confirmed via
		// profiling: 2.01s with the hint (genuine range seek, Filtered: 0)
		// vs 4.5-5.0s without it. Don't drop this index without updating that
		// query first -- forceIndexHint means it errors rather than silently
		// degrading if this index disappears.
		{Collection: "sync", IdxName: "sync_synced_at",
			IdxField: []string{"synced_at"}, Unique: false},

		// Edge collection indexes
		//
		// ArangoDB's built-in `edge` index already covers _from and _to
		// independently on every edge collection, and the planner selects it
		// (verified with db._explain on cve2purl: "edge index scan",
		// selectivity 11.67%). Separate persistent indexes on _to or _from
		// were therefore never read, but every write still had to maintain
		// them -- ~4.2M redundant index entries across cve2purl (3.5M docs),
		// release2cve (564K) and sbom2purl (154K).
		//
		// That write amplification drove continuous RocksDB compaction and
		// held ArangoDB at ~1421m CPU with an idle query load. Dropping the
		// four single-field indexes below took steady state to 5m.
		//
		// Do NOT re-add single-field _to / _from persistent indexes here.
		// Compound indexes whose first field is _from or _to are still
		// worthwhile when they cover extra fields, as below.
		{Collection: "sbom2purl", IdxName: "idx_sbom2purl_from_full_purl", IdxField: []string{"_from", "full_purl"}, Unique: false},
		// Covers the release2cve reads in ResolveOrgAggregatedReleases: all fields are
		// stored on the edge, so no cve vertex fetch and no edge document lookup.
		{Collection: "release2cve", IdxName: "idx_release2cve_from_cover", IdxField: []string{"_from"}, Unique: false,
			Stored: []string{"_to", "package_purl", "cve_id", "severity_rating", "cvss_base_score"}},
	}

	for _, idx := range idxList {
		found := false

		if indexes, err := collections[idx.Collection].Indexes(ctx); err == nil {
			for _, index := range indexes {
				if idx.IdxName == index.Name {
					found = true
					break
				}
			}
		}

		if !found {
			unique := False
			if idx.Unique {
				unique = True
			}
			sparse := False
			if idx.Sparse {
				sparse = True
			}
			indexOptions := arangodb.CreatePersistentIndexOptions{
				Unique:       &unique,
				Sparse:       &sparse,
				Name:         idx.IdxName,
				StoredValues: idx.Stored,
			}
			_, _, err = collections[idx.Collection].EnsurePersistentIndex(ctx, idx.IdxField, &indexOptions)
			if err != nil {
				logger.Sugar().Fatalln("Error creating index:", err)
			} else {
				logger.Sugar().Infof("Created index: %s on %s.%v", idx.IdxName, idx.Collection, idx.IdxField)
			}
		}
	}

	initDone = true

	dbConnection = DBConnection{
		Database:    db,
		Collections: collections,
	}

	logger.Sugar().Infof("Database initialization complete with user management support")

	return dbConnection
}

// FindReleaseByCompositeKey retrieves a release key based on unique identifiers
func FindReleaseByCompositeKey(ctx context.Context, db arangodb.Database, name, version, contentSha string) (string, error) {
	query := `
		FOR r IN release
			FILTER r.name == @name 
			   AND r.version == @version 
			   AND r.contentsha == @contentsha
			LIMIT 1
			RETURN r._key
	`
	bindVars := map[string]interface{}{
		"name":       name,
		"version":    version,
		"contentsha": contentSha,
	}

	cursor, err := db.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: bindVars,
	})
	if err != nil {
		return "", err
	}
	defer cursor.Close()

	if cursor.HasMore() {
		var key string
		_, err := cursor.ReadDocument(ctx, &key)
		if err != nil {
			return "", err
		}
		return key, nil
	}

	return "", nil
}

// FindSBOMByContentHash retrieves an SBOM document from the database by its content hash
func FindSBOMByContentHash(ctx context.Context, db arangodb.Database, contentHash string) (string, error) {
	query := `
		FOR s IN sbom
			FILTER s.contentsha == @hash
			LIMIT 1
			RETURN s._key
	`
	bindVars := map[string]interface{}{
		"hash": contentHash,
	}

	cursor, err := db.Query(ctx, query, &arangodb.QueryOptions{
		BindVars: bindVars,
	})
	if err != nil {
		return "", err
	}
	defer cursor.Close()

	if cursor.HasMore() {
		var key string
		_, err := cursor.ReadDocument(ctx, &key)
		if err != nil {
			return "", err
		}
		return key, nil
	}

	return "", nil
}
