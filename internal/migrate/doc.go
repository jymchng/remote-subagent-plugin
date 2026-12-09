// Package migrate moves a Python (v1) RSAP install in RSAP_HOME over to the Go
// layout, conservatively: it backs the v1 files up, creates only new Go paths,
// records what it created in migration.json, and can roll all of it back.
//
// It never starts or stops a daemon or a session and never touches
// ~/.claude.json.
package migrate
