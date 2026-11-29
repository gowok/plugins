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
	ErrNotConfigured      = errors.New("kafka: no connection available")
	ErrNilRecord          = errors.New("kafka: record is nil")
	errEmptyProduceResult = errors.New("kafka: produce returned no result")
)

type managedState struct {
	producer *kgo.Client
	queue    *queueAdapter
}

var (
	lifecycleMu sync.Mutex
	stateMu     sync.RWMutex
	state       managedState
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
	client := loadState().producer
	if client == nil {
		return some.Empty[*kgo.Client]()
	}
	return some.Of(client)
}

func Queue() some.Some[queue.Queue] {
	adapter := loadState().queue
	if adapter == nil {
		return some.Empty[queue.Queue]()
	}
	return some.Of[queue.Queue](adapter)
}

func Produce(ctx context.Context, record *kgo.Record) (kgo.ProduceResult, error) {
	if err := ctx.Err(); err != nil {
		return kgo.ProduceResult{}, err
	}
	if record == nil {
		return kgo.ProduceResult{}, ErrNilRecord
	}

	client := loadState().producer
	if client == nil {
		return kgo.ProduceResult{}, ErrNotConfigured
	}
	results := client.ProduceSync(ctx, record)
	if len(results) == 0 {
		return kgo.ProduceResult{}, errEmptyProduceResult
	}
	return results[0], nil
}

func Flush(ctx context.Context) error {
	client := loadState().producer
	if client == nil {
		return ErrNotConfigured
	}
	return client.Flush(ctx)
}

func Ping(ctx context.Context) error {
	return pingManagedClient(ctx, loadState().producer)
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

	opts, err := config.buildOptions()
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

	stateMu.Lock()
	state = managedState{
		producer: candidate,
		queue:    candidateQueue,
	}
	stateMu.Unlock()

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
	consumerOpts, err := config.buildConsumerOptions(adapter)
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
	detached := detachState()

	var queueErr error
	if detached.queue != nil {
		queueErr = detached.queue.Close(ctx)
	}
	if detached.producer == nil {
		return queueErr
	}

	flushCtx, cancel := context.WithTimeout(ctx, closeFlushTimeout)
	flushErr := detached.producer.Flush(flushCtx)
	cancel()

	var abortErr error
	if flushErr != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), closeAbortTimeout)
		abortErr = detached.producer.AbortBufferedRecords(cleanupCtx)
		cleanupCancel()
	}
	detached.producer.Close()
	return errors.Join(queueErr, flushErr, abortErr)
}

func detachState() managedState {
	stateMu.Lock()
	defer stateMu.Unlock()

	detached := state
	state = managedState{}
	return detached
}

func clearCurrentQueue(adapter *queueAdapter) {
	stateMu.Lock()
	defer stateMu.Unlock()

	if state.queue == adapter {
		state.queue = nil
	}
}

func loadState() managedState {
	stateMu.RLock()
	defer stateMu.RUnlock()
	return state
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
		managed := loadState()
		producerErr := pingManagedClient(ctx, managed.producer)

		var consumerErr error
		if managed.queue != nil {
			consumerErr = pingManagedClient(ctx, managed.queue.client)
		}
		if err := errors.Join(producerErr, consumerErr); err != nil {
			return ngamux.Map{"status": "DOWN"}
		}
		return ngamux.Map{"status": "UP"}
	}
}
