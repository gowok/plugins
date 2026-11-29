//go:build integration

package kafka

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	kgo "github.com/twmb/franz-go/pkg/kgo"
)

func TestRealKafka(t *testing.T) {
	brokers := realKafkaTestBrokers(t)
	topic := strings.TrimSpace(os.Getenv("KAFKA_TEST_TOPIC"))
	if topic == "" {
		topic = "gowok-kafka-plugin-test"
	}
	setupKafka(t, brokers...)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := configureKafkaWithContext(ctx); err != nil {
		t.Fatalf("configure real Kafka: %v", err)
	}

	result, err := Produce(ctx, &kgo.Record{Topic: topic, Key: []byte("integration"), Value: []byte("ok")})
	if err != nil {
		t.Fatalf("produce to real Kafka: %v", err)
	}
	if result.Err != nil {
		t.Fatalf("real Kafka delivery error: %v", result.Err)
	}
	if err := Flush(ctx); err != nil {
		t.Fatalf("flush real Kafka: %v", err)
	}
	if err := Ping(ctx); err != nil {
		t.Fatalf("ping real Kafka: %v", err)
	}
}

func realKafkaTestBrokers(t *testing.T) []string {
	t.Helper()
	value := strings.TrimSpace(os.Getenv("KAFKA_TEST_BROKERS"))
	if value == "" {
		t.Skip("set KAFKA_TEST_BROKERS to run the real Kafka integration test")
	}
	brokers := strings.Split(value, ",")
	for index := range brokers {
		brokers[index] = strings.TrimSpace(brokers[index])
	}
	return brokers
}
