package main

import "time"

// nowISO is the current time as the ingestor writes timestamps (RFC 3339
// UTC), for fixtures that used SQLite's datetime('now').
func nowISO() string { return time.Now().UTC().Format(time.RFC3339) }
