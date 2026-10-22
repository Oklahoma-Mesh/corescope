module github.com/corescope/migrate

go 1.25.0

require (
	github.com/mattn/go-sqlite3 v1.14.52
	github.com/meshcore-analyzer/dbschema v0.0.0
)

require github.com/meshcore-analyzer/store v0.0.0 // indirect

replace github.com/meshcore-analyzer/dbschema => ../../internal/dbschema

replace github.com/meshcore-analyzer/store => ../../internal/store

replace github.com/meshcore-analyzer/pgconn => ../../internal/pgconn
