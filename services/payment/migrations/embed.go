// Package migrations embeds the SQL migrations of the payment service.
package migrations

import "embed"

// FS holds every goose migration file of the payment service.
//
//go:embed *.sql
var FS embed.FS
