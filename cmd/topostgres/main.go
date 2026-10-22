// Command topostgres copies a CoreScope SQLite analyzer database into an
// empty Postgres database: the move described under "Data migration" in
// docs/postgres-migration.md. The SQLite file must be at this build's
// schema with its migrations finished, so run this build's ingestor on it
// first; the file is opened read-only.
//
//	topostgres -sqlite /data/meshcore.db -postgres 'postgres://user:pass@host/db'
//
// -postgres defaults to $CORESCOPE_POSTGRES_DSN. The accounts of user
// management (-users, by default the users.db beside the SQLite file, if
// there is one) go into the database's users schema, where the server keeps
// them on Postgres. Exits non-zero, with the reason, if a source is not
// ready, the target is not empty, or any table's row count differs after the
// copy.
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	_ "github.com/mattn/go-sqlite3"
	"github.com/meshcore-analyzer/dbconfig"
	"github.com/meshcore-analyzer/dbschema"
	"github.com/meshcore-analyzer/pgconn"
	"github.com/meshcore-analyzer/store/migrate"
	"github.com/meshcore-analyzer/users"
)

func main() {
	sqlitePath := flag.String("sqlite", "", "SQLite analyzer database to copy (required)")
	dsn := flag.String("postgres", os.Getenv(dbconfig.PostgresEnv), "Postgres connection string of an empty database (default $"+dbconfig.PostgresEnv+")")
	usersPath := flag.String("users", "", "users.db to copy too (default: users.db beside -sqlite, if present; \"none\" to skip)")
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[topostgres] ")
	if *sqlitePath == "" || *dsn == "" {
		flag.Usage()
		os.Exit(2)
	}
	if *usersPath == "" {
		if p := filepath.Join(filepath.Dir(*sqlitePath), "users.db"); fileExists(p) {
			*usersPath = p
		}
	}
	if *usersPath == "none" {
		*usersPath = ""
	}
	if err := run(*sqlitePath, *usersPath, *dsn, log.Printf); err != nil {
		log.Fatal(err)
	}
	log.Printf("done: %s copied", *sqlitePath)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// run checks the databases and copies the SQLite ones into Postgres: the
// accounts first (usersPath, if not empty), then the analyzer database.
func run(sqlitePath, usersPath, dsn string, logf func(string, ...interface{})) error {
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
	if usersPath != "" {
		if err := copyUsers(usersPath, dsn, logf); err != nil {
			return err
		}
	}
	return migrate.Run(src, dst, logf)
}

// copyUsers copies a users.db into the users schema of the Postgres database.
func copyUsers(path, dsn string, logf func(string, ...interface{})) error {
	if !fileExists(path) {
		return fmt.Errorf("users database %s does not exist", path)
	}
	src, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := users.OpenPostgres(dsn, users.PostgresSchema)
	if err != nil {
		return err
	}
	defer dst.Close()
	n, err := users.CopyToPostgres(src, dst)
	if err != nil {
		return err
	}
	logf("%-44s %9d rows", "accounts (users."+users.PostgresSchema+")", n)
	return nil
}
