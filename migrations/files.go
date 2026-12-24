// Package migrations holds the journal's schema, one numbered file for each change.
package migrations

import "embed"

//go:embed *.sql
var Files embed.FS
