package kafka

import (
	"context"
	"errors"

	kgo "github.com/twmb/franz-go/pkg/kgo"
)

var errEmptyProduceResult = errors.New("kafka: produce returned no result")

func Produce(ctx context.Context, record *kgo.Record) (kgo.ProduceResult, error) {
	if err := ctx.Err(); err != nil {
		return kgo.ProduceResult{}, err
	}
	if record == nil {
		return kgo.ProduceResult{}, ErrNilRecord
	}

	client := loadClient()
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
	client := loadClient()
	if client == nil {
		return ErrNotConfigured
	}
	return client.Flush(ctx)
}

func Ping(ctx context.Context) error {
	client := loadClient()
	if client == nil {
		return ErrNotConfigured
	}

	pingCtx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
	defer cancel()
	return client.Ping(pingCtx)
}
