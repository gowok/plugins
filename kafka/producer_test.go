package kafka

import (
	"context"
	"testing"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	kgo "github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func TestProduceSuccess(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	assertNoKafkaError(t, configureKafka(t))
	record := &kgo.Record{Topic: testTopic, Key: []byte("order-1"), Value: []byte("created")}

	result, err := Produce(kafkaTestContext(t), record)
	assertNoKafkaError(t, err)
	assertNoKafkaError(t, result.Err)
	if result.Record != record {
		t.Fatalf("Produce() record = %p, want %p", result.Record, record)
	}
	if result.Record.Partition != 0 || result.Record.Offset != 0 {
		t.Fatalf("Produce() position = %d:%d, want 0:0", result.Record.Partition, result.Record.Offset)
	}
	partition := cluster.PartitionInfo(testTopic, 0)
	if partition == nil || partition.HighWatermark != 1 {
		t.Fatalf("partition after Produce() = %#v, want one record", partition)
	}
}

func TestProduceChecksContextBeforeRecord(t *testing.T) {
	setupKafka(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := Produce(ctx, nil)
	assertKafkaErrorIs(t, err, context.Canceled)
}

func TestProduceRejectsNilRecord(t *testing.T) {
	setupKafka(t)

	_, err := Produce(kafkaTestContext(t), nil)
	assertKafkaErrorIs(t, err, ErrNilRecord)
}

func TestProduceRequiresClient(t *testing.T) {
	setupKafka(t)

	_, err := Produce(kafkaTestContext(t), &kgo.Record{Topic: testTopic, Value: []byte("value")})
	assertKafkaErrorIs(t, err, ErrNotConfigured)
}

func TestProduceReturnsDeliveryError(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	assertNoKafkaError(t, configureKafka(t))
	fault := cluster.Fault(kfake.Fault{
		Keys:  []kmsg.Key{kmsg.Produce},
		Topic: testTopic,
		Err:   kerr.PolicyViolation,
		Count: -1,
	})
	t.Cleanup(fault.Remove)

	result, err := Produce(kafkaTestContext(t), &kgo.Record{Topic: testTopic, Value: []byte("value")})
	assertNoKafkaError(t, err)
	assertKafkaErrorIs(t, result.Err, kerr.PolicyViolation)
}

func TestFlushWaitsForBufferedRecords(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	assertNoKafkaError(t, configureKafka(t))
	client := requireKafkaClient(t)
	ctx := kafkaTestContext(t)
	var promise kgo.FirstErrPromise
	client.Produce(ctx, &kgo.Record{Topic: testTopic, Value: []byte("buffered")}, promise.Promise())

	assertNoKafkaError(t, Flush(ctx))
	assertNoKafkaError(t, promise.Err())
}

func TestPingConfiguredAndCanceled(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	assertNoKafkaError(t, configureKafka(t))
	assertNoKafkaError(t, Ping(kafkaTestContext(t)))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assertKafkaErrorIs(t, Ping(ctx), context.Canceled)
}

func TestOperationsAfterClose(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	assertNoKafkaError(t, configureKafka(t))
	assertNoKafkaError(t, Close(kafkaTestContext(t)))

	_, err := Produce(kafkaTestContext(t), &kgo.Record{Topic: testTopic, Value: []byte("value")})
	assertKafkaErrorIs(t, err, ErrNotConfigured)
	assertKafkaErrorIs(t, Flush(kafkaTestContext(t)), ErrNotConfigured)
	assertKafkaErrorIs(t, Ping(kafkaTestContext(t)), ErrNotConfigured)
	if !Client().IsEmpty() {
		t.Fatal("Client() returned a client after Close()")
	}
}
