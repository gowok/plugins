// Package kafka manages a producer-first Kafka client using franz-go.
package kafka

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/gowok/fp/some"
	"github.com/gowok/gowok"
	"github.com/gowok/gowok/queue"
	"github.com/ngamux/ngamux"
	kgo "github.com/twmb/franz-go/pkg/kgo"
)

const (
	plugin             = "kafka"
	healthCheckTimeout = 5 * time.Second
	closeFlushTimeout  = 10 * time.Second
	closeAbortTimeout  = 5 * time.Second
)

var (
	ErrNotConfigured = errors.New("kafka: no connection available")
	ErrNilRecord     = errors.New("kafka: record is nil")
)

var (
	lifecycleMu     sync.Mutex
	clientMu        sync.RWMutex
	current         *kgo.Client
	currentConsumer *kgo.Client
	currentQueue    *queueAdapter
)

type ConfigureInput struct {
	OnError func(error)
}

func Configure(input *ConfigureInput) func(context.Context) {
	onError := logConfigureError
	if input != nil && input.OnError != nil {
		onError = input.OnError
	}

	return func(ctx context.Context) {
		lifecycleMu.Lock()
		err := configureLocked(ctx)
		lifecycleMu.Unlock()
		if err != nil {
			onError(err)
		}
	}
}

func Client() some.Some[*kgo.Client] {
	client := loadClient()
	if client == nil {
		return some.Empty[*kgo.Client]()
	}
	return some.Of(client)
}

func Queue() some.Some[queue.Queue] {
	adapter := loadCurrentQueue()
	if adapter == nil {
		return some.Empty[queue.Queue]()
	}
	return some.Of[queue.Queue](adapter)
}

func Close(ctx context.Context) error {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	return closeClientLocked(ctx)
}

func configureLocked(ctx context.Context) error {
	if err := closeClientLocked(ctx); err != nil {
		return err
	}

	config, err := decodeConfig()
	if err != nil {
		return err
	}
	if !config.Enabled {
		return nil
	}
	if err := validateConfig(&config); err != nil {
		return err
	}

	opts, err := buildOptions(config)
	if err != nil {
		return err
	}
	candidate, err := kgo.NewClient(opts...)
	if err != nil {
		return err
	}
	if err := pingManagedClient(ctx, candidate); err != nil {
		candidate.Close()
		return err
	}

	candidateQueue, err := configureQueueCandidate(ctx, config, candidate)
	if err != nil {
		candidate.Close()
		return err
	}

	clientMu.Lock()
	current = candidate
	currentQueue = candidateQueue
	currentConsumer = nil
	if candidateQueue != nil {
		currentConsumer = candidateQueue.client
	}
	clientMu.Unlock()

	gowok.Health.Add(plugin, healthFunc())
	return nil
}

func configureQueueCandidate(
	ctx context.Context,
	config Config,
	producer *kgo.Client,
) (*queueAdapter, error) {
	if config.Queue == nil {
		return nil, nil
	}

	adapter, err := newQueueAdapter(*config.Queue, producer)
	if err != nil {
		return nil, err
	}
	consumerOpts, err := buildConsumerOptions(config, adapter)
	if err != nil {
		return nil, err
	}
	consumer, err := kgo.NewClient(consumerOpts...)
	if err != nil {
		return nil, err
	}
	if err := pingManagedClient(ctx, consumer); err != nil {
		consumer.Close()
		return nil, err
	}

	adapter.start(consumer)
	return adapter, nil
}

func closeClientLocked(ctx context.Context) error {
	producer, consumer, adapter := detachClients()

	var queueErr error
	if adapter != nil {
		queueErr = adapter.Close(ctx)
	}
	if consumer != nil && adapter == nil {
		consumer.Close()
	}
	if producer == nil {
		return queueErr
	}

	flushCtx, cancel := context.WithTimeout(ctx, closeFlushTimeout)
	flushErr := producer.Flush(flushCtx)
	cancel()

	var abortErr error
	if flushErr != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), closeAbortTimeout)
		abortErr = producer.AbortBufferedRecords(cleanupCtx)
		cleanupCancel()
	}
	producer.Close()
	return errors.Join(queueErr, flushErr, abortErr)
}

func detachClients() (*kgo.Client, *kgo.Client, *queueAdapter) {
	clientMu.Lock()
	defer clientMu.Unlock()

	producer := current
	consumer := currentConsumer
	adapter := currentQueue
	current = nil
	currentConsumer = nil
	currentQueue = nil
	return producer, consumer, adapter
}

func clearCurrentQueue(adapter *queueAdapter) {
	clientMu.Lock()
	defer clientMu.Unlock()

	if currentQueue == adapter {
		currentQueue = nil
		currentConsumer = nil
	}
}

func loadClient() *kgo.Client {
	clientMu.RLock()
	defer clientMu.RUnlock()
	return current
}

func loadConsumerClient() *kgo.Client {
	clientMu.RLock()
	defer clientMu.RUnlock()
	return currentConsumer
}

func loadCurrentQueue() *queueAdapter {
	clientMu.RLock()
	defer clientMu.RUnlock()
	return currentQueue
}

func pingManagedClient(ctx context.Context, client *kgo.Client) error {
	if client == nil {
		return ErrNotConfigured
	}

	pingCtx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
	defer cancel()
	return client.Ping(pingCtx)
}

func logConfigureError(err error) {
	slog.Error("kafka configure failed", "plugin", plugin, "error", err)
}

func healthFunc() func() any {
	return func() any {
		ctx := context.Background()
		producerErr := pingManagedClient(ctx, loadClient())
		consumer := loadConsumerClient()

		var consumerErr error
		if consumer != nil {
			consumerErr = pingManagedClient(ctx, consumer)
		}
		if err := errors.Join(producerErr, consumerErr); err != nil {
			return ngamux.Map{"status": "DOWN"}
		}
		return ngamux.Map{"status": "UP"}
	}
}
