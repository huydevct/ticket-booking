// Package vktest starts a throwaway Valkey in Docker (testcontainers). Only test code imports it.
package vktest

import (
	"context"
	"fmt"

	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	tcvalkey "github.com/testcontainers/testcontainers-go/modules/valkey"
)

// Image matches the version used in compose.yaml.
const Image = "valkey/valkey:9.2.1-alpine"

// Server is a running test Valkey.
type Server struct {
	Client    *redis.Client
	URL       string
	container *tcvalkey.ValkeyContainer
}

// Start runs a Valkey container and connects to it.
func Start(ctx context.Context) (*Server, error) {
	ctr, err := tcvalkey.Run(ctx, Image)
	if err != nil {
		return nil, fmt.Errorf("start valkey container: %w", err)
	}
	s := &Server{container: ctr}
	if s.URL, err = ctr.ConnectionString(ctx); err != nil {
		s.Close()
		return nil, fmt.Errorf("valkey connection string: %w", err)
	}
	opts, err := redis.ParseURL(s.URL)
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("parse valkey url: %w", err)
	}
	s.Client = redis.NewClient(opts)
	return s, nil
}

// Close disconnects and removes the container.
func (s *Server) Close() {
	if s.Client != nil {
		_ = s.Client.Close()
	}
	if s.container != nil {
		_ = testcontainers.TerminateContainer(s.container)
	}
}
