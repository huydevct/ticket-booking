// Package redpandatest starts a throwaway Redpanda (Kafka API) in Docker for tests (testcontainers).
// Only test code imports it.
package redpandatest

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/redpanda"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/huydevct/ticket-booking/pkg/kafkax"
)

// Image matches the version used in compose.yaml.
const Image = "redpandadata/redpanda:v26.3.1"

// Cluster is a running single-node Redpanda.
type Cluster struct {
	Brokers   []string
	container *redpanda.Container
}

// Start runs a Redpanda container.
func Start(ctx context.Context) (*Cluster, error) {
	ctr, err := redpanda.Run(ctx, Image)
	if err != nil {
		return nil, fmt.Errorf("start redpanda container: %w", err)
	}
	broker, err := ctr.KafkaSeedBroker(ctx)
	if err != nil {
		_ = testcontainers.TerminateContainer(ctr)
		return nil, fmt.Errorf("redpanda broker address: %w", err)
	}
	return &Cluster{Brokers: []string{broker}, container: ctr}, nil
}

// Close stops the container.
func (c *Cluster) Close() {
	if c != nil && c.container != nil {
		_ = testcontainers.TerminateContainer(c.container)
	}
}

// Config returns a kafkax configuration for the cluster.
func (c *Cluster) Config(clientID string) kafkax.Config {
	return kafkax.Config{Brokers: c.Brokers, ClientID: clientID, Partitions: 3, ReplicationFactor: 1}
}

var seq atomic.Int64

// Unique returns a name unique within the test run (topics and groups of one test must not
// collide with another's).
func Unique(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", strings.ReplaceAll(prefix, "/", "-"), time.Now().UnixNano()%1_000_000, seq.Add(1))
}

// ReadAll consumes topic from the beginning until it has n records or the timeout passes.
func (c *Cluster) ReadAll(ctx context.Context, topic string, n int, timeout time.Duration) ([]kafkax.Message, error) {
	cl, err := kgo.NewClient(kgo.SeedBrokers(c.Brokers...), kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		return nil, err
	}
	defer cl.Close()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var out []kafkax.Message
	for len(out) < n {
		fetches := cl.PollFetches(ctx)
		if ctx.Err() != nil {
			return out, fmt.Errorf("read %s: got %d of %d records: %w", topic, len(out), n, ctx.Err())
		}
		fetches.EachRecord(func(r *kgo.Record) { out = append(out, kafkax.FromRecord(r)) })
	}
	return out, nil
}
