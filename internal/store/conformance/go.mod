// Conformance tests for internal/store, run against Postgres.
// A module of its own so the database driver stays out of internal/store's
// go.mod and therefore out of the server and ingestor builds.
module github.com/meshcore-analyzer/store/conformance

go 1.25.0

require (
	github.com/jackc/pgx/v5 v5.11.0
	github.com/meshcore-analyzer/pgconn v0.0.0
	github.com/meshcore-analyzer/store v0.0.0
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	golang.org/x/sync v0.17.0 // indirect
	golang.org/x/text v0.29.0 // indirect
)

replace (
	github.com/meshcore-analyzer/pgconn => ../../pgconn
	github.com/meshcore-analyzer/store => ../
)
