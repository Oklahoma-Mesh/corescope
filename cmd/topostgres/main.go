// Command topostgres copies a CoreScope SQLite analyzer database into an
// empty Postgres database: the move described under "Data migration" in
// docs/postgres-migration.md. The SQLite file must be at this build's
// schema with its migrations finished, so run this build's ingestor on it
// first; the file is opened read-only.
//
//	topostgres -sqlite /data/meshcore.db -postgres 'postgres://user:pass@host/db'
//
// -postgres defaults to $CORESCOPE_POSTGRES_DSN. Exits non-zero, with the
// reason, if the source is not ready, the target is not empty, or any table's
// row count differs after the copy.
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"

	_ "github.com/mattn/go-sqlite3"
	"github.com/meshcore-analyzer/dbconfig"
	"github.com/meshcore-analyzer/dbschema"
	"github.com/meshcore-analyzer/pgconn"
	"github.com/meshcore-analyzer/store/migrate"
)

func main() {
	sqlitePath := flag.String("sqlite", "", "SQLite analyzer database to copy (required)")
	dsn := flag.String("postgres", os.Getenv(dbconfig.PostgresEnv), "Postgres connection string of an empty database (default $"+dbconfig.PostgresEnv+")")
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[topostgres] ")
	if *sqlitePath == "" || *dsn == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*sqlitePath, *dsn, log.Printf); err != nil {
		log.Fatal(err)
	}
	log.Printf("done: %s copied", *sqlitePath)
}

// run checks both databases and copies one into the other.
func run(sqlitePath, dsn string, logf func(string, ...interface{})) error {
	if _, err := os.Stat(sqlitePath); err != nil {
		return err
	}
	src, err := sql.Open("sqlite3", "file:"+sqlitePath+"?mode=ro")
	if err != nil {
		return err
	}
	defer src.Close()
	if err := dbschema.AssertReady(src); err != nil {
		return fmt.Errorf("%s is not at this build's schema (run this build's ingestor on it first): %w", sqlitePath, err)
	}
	dst, err := pgconn.Open(dsn)
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := dst.Ping(); err != nil {
		return fmt.Errorf("connecting to Postgres: %w", err)
	}
	if err := pgconn.CheckCollation(dst); err != nil {
		return err
	}
	return migrate.Run(src, dst, logf)
}
