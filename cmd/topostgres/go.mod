module github.com/corescope/topostgres

go 1.25.0

require (
	github.com/mattn/go-sqlite3 v1.14.52
	github.com/meshcore-analyzer/dbconfig v0.0.0
	github.com/meshcore-analyzer/dbschema v0.0.0
	github.com/meshcore-analyzer/pgconn v0.0.0
	github.com/meshcore-analyzer/store v0.0.0
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.11.0 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	golang.org/x/sync v0.17.0 // indirect
	golang.org/x/text v0.29.0 // indirect
)

replace github.com/meshcore-analyzer/dbconfig => ../../internal/dbconfig

replace github.com/meshcore-analyzer/dbschema => ../../internal/dbschema

replace github.com/meshcore-analyzer/pgconn => ../../internal/pgconn

replace github.com/meshcore-analyzer/store => ../../internal/store
