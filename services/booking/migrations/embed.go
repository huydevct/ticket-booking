// Package migrations embeds the SQL migrations so tests (and later a migration job)
// can apply them without depending on the working directory.
package migrations

import "embed"

// FS holds every goose migration file of the booking service.
//
//go:embed *.sql
var FS embed.FS
