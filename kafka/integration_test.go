//go:build integration

package kafka

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gowok/gowok/queue"
	kgo "github.com/twmb/franz-go/pkg/kgo"
)

func TestRealKafka(t *testing.T) {
	brokers := realKafkaTestBrokers(t)
	topic := realKafkaTestTopic(t)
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

func TestRealKafkaQueue(t *testing.T) {
	brokers := realKafkaTestBrokers(t)
	topic := realKafkaTestTopic(t)
	runID := strconv.FormatInt(time.Now().UnixNano(), 10)
	group := "gowok-kafka-queue-test-" + runID
	isolateKafkaState(t)
	setKafkaConfig(t, queueKafkaConfig(brokers, group, topic))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := configureKafkaWithContext(ctx); err != nil {
		t.Fatalf("configure real Kafka queue: %v", err)
	}
	q := requireKafkaQueue(t)
	if err := q.Enqueue(ctx, topic, queue.Message{
		ID:        runID,
		Payload:   []byte("committed"),
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("enqueue to real Kafka: %v", err)
	}
	var (
		delivery queue.Delivery
		err      error
	)
	for {
		delivery, err = q.Receive(ctx, topic)
		if err != nil {
			t.Fatalf("receive from real Kafka: %v", err)
		}
		if delivery.Message.ID != runID {
			ackRealKafkaDelivery(t, ctx, q, delivery.Receipt)
			continue
		}
		break
	}
	if string(delivery.Message.Payload) != "committed" {
		t.Fatalf("unexpected first delivery: %#v", delivery.Message)
	}
	if err := q.Ack(ctx, delivery.Receipt); err != nil {
		t.Fatalf("ack real Kafka delivery: %v", err)
	}
	if err := Close(ctx); err != nil {
		t.Fatalf("close real Kafka queue: %v", err)
	}

	if err := configureKafkaWithContext(ctx); err != nil {
		t.Fatalf("reopen real Kafka queue with the same group: %v", err)
	}
	q = requireKafkaQueue(t)
	if err := q.Enqueue(ctx, topic, queue.Message{
		ID:        runID,
		Payload:   []byte("sentinel"),
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("enqueue real Kafka sentinel: %v", err)
	}

	for {
		delivery, err = q.Receive(ctx, topic)
		if err != nil {
			t.Fatalf("receive after reopen: %v", err)
		}
		if delivery.Message.ID != runID {
			ackRealKafkaDelivery(t, ctx, q, delivery.Receipt)
			continue
		}
		if string(delivery.Message.Payload) == "committed" {
			t.Fatal("committed delivery was duplicated after reopening the same consumer group")
		}
		if string(delivery.Message.Payload) != "sentinel" {
			t.Fatalf("unexpected delivery for run %q: %q", runID, delivery.Message.Payload)
		}
		if err := q.Ack(ctx, delivery.Receipt); err != nil {
			t.Fatalf("ack real Kafka sentinel: %v", err)
		}
		return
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

func realKafkaTestTopic(t *testing.T) string {
	t.Helper()
	topic := strings.TrimSpace(os.Getenv("KAFKA_TEST_TOPIC"))
	if topic == "" {
		t.Skip("set KAFKA_TEST_TOPIC to a pre-created topic for the real Kafka integration test")
	}
	return topic
}

func ackRealKafkaDelivery(t *testing.T, ctx context.Context, q queue.Queue, receipt string) {
	t.Helper()
	if err := q.Ack(ctx, receipt); err != nil {
		t.Fatalf("ack real Kafka delivery: %v", err)
	}
}
