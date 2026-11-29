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
	lifecycleMu sync.Mutex
	clientMu    sync.RWMutex
	current     *kgo.Client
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

	startupCtx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
	defer cancel()
	if err := candidate.Ping(startupCtx); err != nil {
		candidate.Close()
		return err
	}

	clientMu.Lock()
	current = candidate
	clientMu.Unlock()
	gowok.Health.Add(plugin, healthFunc())
	return nil
}

func closeClientLocked(ctx context.Context) error {
	client := detachClient()
	if client == nil {
		return nil
	}

	flushCtx, cancel := context.WithTimeout(ctx, closeFlushTimeout)
	flushErr := client.Flush(flushCtx)
	cancel()

	var abortErr error
	if flushErr != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), closeAbortTimeout)
		abortErr = client.AbortBufferedRecords(cleanupCtx)
		cleanupCancel()
	}
	client.Close()
	return errors.Join(flushErr, abortErr)
}

func detachClient() *kgo.Client {
	clientMu.Lock()
	defer clientMu.Unlock()

	client := current
	current = nil
	return client
}

func loadClient() *kgo.Client {
	clientMu.RLock()
	defer clientMu.RUnlock()
	return current
}

func logConfigureError(err error) {
	slog.Error("kafka configure failed", "plugin", plugin, "error", err)
}

func healthFunc() func() any {
	return func() any {
		if err := Ping(context.Background()); err != nil {
			return ngamux.Map{"status": "DOWN"}
		}
		return ngamux.Map{"status": "UP"}
	}
}
