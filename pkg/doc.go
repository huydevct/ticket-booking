// Package pkg is the root of the shared Go module of the ticket-booking monorepo.
//
// Only code that is genuinely shared by several services lives here (logging, clock,
// service-to-service authentication, gRPC helpers). Business logic never does.
package pkg
