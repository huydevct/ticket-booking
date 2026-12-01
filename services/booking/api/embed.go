// Package api holds the HTTP API contract of the booking service.
//
// openapi.yaml is written by hand (contract-first) and is the source of truth for clients.
// The e2e tests validate every real response against it, so it cannot drift from the code.
package api

import _ "embed"

// OpenAPI is the OpenAPI 3.0 document of the booking API.
//
//go:embed openapi.yaml
var OpenAPI []byte
