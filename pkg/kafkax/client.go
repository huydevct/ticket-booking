package kafkax

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

// Config is the connection to the Kafka (Redpanda) cluster.
type Config struct {
	Brokers  []string
	ClientID string
	// Partitions and ReplicationFactor are used when topics are created (EnsureTopics).
	Partitions        int32
	ReplicationFactor int16
}

func (c Config) baseOpts() []kgo.Opt {
	return []kgo.Opt{kgo.SeedBrokers(c.Brokers...), kgo.ClientID(c.ClientID)}
}

// NewProducer returns a client for producing.
//
// The producer is idempotent (franz-go default) and waits for all in-sync replicas: a broker
// retry can neither duplicate nor reorder records of one partition.
func NewProducer(c Config, opts ...kgo.Opt) (*kgo.Client, error) {
	all := append(c.baseOpts(),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProducerLinger(5*time.Millisecond),
		// Give up on a record after this long instead of retrying forever; the caller (outbox relay)
		// keeps the row and tries again later.
		kgo.RecordDeliveryTimeout(30*time.Second),
	)
	cl, err := kgo.NewClient(append(all, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("kafka producer: %w", err)
	}
	return cl, nil
}

// NewTailReader returns a client that reads every partition of the topics without a consumer group,
// starting at the end. Every instance therefore receives every new record (broadcast), and nothing
// is committed: a restarted reader simply continues from the then-latest records.
//
// It suits fan-out of transient notifications (the realtime service pushing seat changes to the
// clients connected to each replica), not work that must be done exactly once per record.
func NewTailReader(c Config, topics ...string) (*kgo.Client, error) {
	cl, err := kgo.NewClient(append(c.baseOpts(),
		kgo.ConsumeTopics(topics...),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtEnd()),
		// New partitions are picked up on the next metadata refresh.
		kgo.MetadataMaxAge(30*time.Second),
	)...)
	if err != nil {
		return nil, fmt.Errorf("kafka tail reader: %w", err)
	}
	return cl, nil
}

// EnsureTopics creates the topics that do not exist yet. Existing topics are left unchanged.
func EnsureTopics(ctx context.Context, c Config, topics ...string) error {
	cl, err := kgo.NewClient(c.baseOpts()...)
	if err != nil {
		return fmt.Errorf("kafka admin: %w", err)
	}
	defer cl.Close()
	partitions, rf := c.Partitions, c.ReplicationFactor
	if partitions <= 0 {
		partitions = 3
	}
	if rf <= 0 {
		rf = 1
	}
	res, err := kadm.NewClient(cl).CreateTopics(ctx, partitions, rf, nil, topics...)
	if err != nil {
		return fmt.Errorf("create topics: %w", err)
	}
	var errs []error
	for _, r := range res.Sorted() {
		if r.Err != nil && !errors.Is(r.Err, kerr.TopicAlreadyExists) {
			errs = append(errs, fmt.Errorf("create topic %s: %w", r.Topic, r.Err))
		}
	}
	return errors.Join(errs...)
}

// Ping checks that a broker answers (used by readiness probes).
func Ping(ctx context.Context, cl *kgo.Client) error {
	if err := cl.Ping(ctx); err != nil {
		return fmt.Errorf("kafka: %w", err)
	}
	return nil
}
