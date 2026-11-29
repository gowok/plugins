package kafka

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/gowok/gowok/queue"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	kgo "github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

const (
	queueTestTopic      = "gowok-queue-orders"
	queueTestOtherTopic = "gowok-queue-payments"
)

func TestNewQueueAdapterBufferSize(t *testing.T) {
	tests := []struct {
		name       string
		configured int
		want       int
	}{
		{name: "default", want: defaultQueueBufferPerTopic},
		{name: "configured", configured: 3, want: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			adapter, err := newQueueAdapter(QueueConfig{
				GroupID:        "orders-workers",
				Topics:         []string{queueTestTopic},
				BufferPerTopic: tt.configured,
			}, nil)
			assertNoKafkaError(t, err)
			if got := cap(adapter.channels[queueTestTopic]); got != tt.want {
				t.Fatalf("topic buffer capacity = %d, want %d", got, tt.want)
			}
			assertNoKafkaError(t, adapter.Close(kafkaTestContext(t)))
		})
	}
}

func TestQueueEnqueueReceiveMapsMessage(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	q, _, _ := setupKafkaQueue(t, cluster, "orders-mapping", queueTestTopic)
	createdAt := time.Date(2026, time.November, 29, 12, 30, 45, int(123*time.Millisecond), time.UTC)
	message := queue.Message{
		ID:        "order-123",
		Payload:   []byte(`{"status":"created"}`),
		Headers:   map[string]string{"trace-id": "trace-123", "source": "orders"},
		CreatedAt: createdAt,
	}

	assertNoKafkaError(t, q.Enqueue(kafkaTestContext(t), queueTestTopic, message))
	delivery, err := q.Receive(kafkaTestContext(t), queueTestTopic)
	assertNoKafkaError(t, err)
	if delivery.Message.ID != message.ID {
		t.Fatalf("message ID = %q, want %q", delivery.Message.ID, message.ID)
	}
	if !bytes.Equal(delivery.Message.Payload, message.Payload) {
		t.Fatalf("message payload = %q, want %q", delivery.Message.Payload, message.Payload)
	}
	if !reflect.DeepEqual(delivery.Message.Headers, message.Headers) {
		t.Fatalf("message headers = %#v, want %#v", delivery.Message.Headers, message.Headers)
	}
	if !delivery.Message.CreatedAt.Equal(createdAt) {
		t.Fatalf("message timestamp = %v, want %v", delivery.Message.CreatedAt, createdAt)
	}
	if delivery.Receipt == "" {
		t.Fatal("Receive() returned an empty receipt")
	}
	assertNoKafkaError(t, q.Ack(kafkaTestContext(t), delivery.Receipt))
}

func TestQueueEnqueueReceiveRejectsUnknownTopic(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	q, _, _ := setupKafkaQueue(t, cluster, "orders-unknown-topic", queueTestTopic)

	err := q.Enqueue(kafkaTestContext(t), "missing", queue.Message{Payload: []byte("value")})
	assertKafkaErrorIs(t, err, ErrUnknownTopic)
	_, err = q.Receive(kafkaTestContext(t), "missing")
	assertKafkaErrorIs(t, err, ErrUnknownTopic)
}

func TestQueueNilPayloadIsTombstone(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	q, _, _ := setupKafkaQueue(t, cluster, "orders-tombstone", queueTestTopic)

	assertNoKafkaError(t, q.Enqueue(kafkaTestContext(t), queueTestTopic, queue.Message{
		ID:      "order-deleted",
		Payload: nil,
	}))
	delivery, err := q.Receive(kafkaTestContext(t), queueTestTopic)
	assertNoKafkaError(t, err)
	if delivery.Message.Payload != nil {
		t.Fatalf("tombstone payload = %#v, want nil", delivery.Message.Payload)
	}
	assertNoKafkaError(t, q.Ack(kafkaTestContext(t), delivery.Receipt))
}

func TestQueueDefaultOffsetResetIsEarliest(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	seed := newOptionsClient(t, Config{Brokers: cluster.ListenAddrs()})
	results := seed.ProduceSync(kafkaTestContext(t), &kgo.Record{
		Topic: queueTestTopic,
		Key:   []byte("before-start"),
		Value: []byte("retained"),
	})
	if len(results) == 0 {
		t.Fatal("ProduceSync() returned no result")
	}
	assertNoKafkaError(t, results[0].Err)

	q, _, _ := setupKafkaQueue(t, cluster, "orders-earliest", queueTestTopic)
	delivery, err := q.Receive(kafkaTestContext(t), queueTestTopic)
	assertNoKafkaError(t, err)
	if delivery.Message.ID != "before-start" {
		t.Fatalf("message ID = %q, want before-start", delivery.Message.ID)
	}
	assertNoKafkaError(t, q.Ack(kafkaTestContext(t), delivery.Receipt))
}

func TestQueueReceiveBlocksUntilDeadline(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	q, _, _ := setupKafkaQueue(t, cluster, "orders-blocking", queueTestTopic)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := q.Receive(ctx, queueTestTopic)
	assertKafkaErrorIs(t, err, context.DeadlineExceeded)
}

func TestQueueReceiveCancellationPreservesBufferedRecord(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	q, _, _ := setupKafkaQueue(t, cluster, "orders-canceled-receive", queueTestTopic)
	assertNoKafkaError(t, q.Enqueue(kafkaTestContext(t), queueTestTopic, queue.Message{
		ID:      "retained",
		Payload: []byte("value"),
	}))

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := q.Receive(canceledCtx, queueTestTopic)
	assertKafkaErrorIs(t, err, context.Canceled)

	expiredCtx, expire := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expire()
	_, err = q.Receive(expiredCtx, queueTestTopic)
	assertKafkaErrorIs(t, err, context.DeadlineExceeded)

	delivery, err := q.Receive(kafkaTestContext(t), queueTestTopic)
	assertNoKafkaError(t, err)
	if delivery.Message.ID != "retained" {
		t.Fatalf("message ID = %q, want retained", delivery.Message.ID)
	}
	assertNoKafkaError(t, q.Ack(kafkaTestContext(t), delivery.Receipt))
}

func TestQueueConcurrentReceiversIsolateTopics(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic, queueTestOtherTopic)
	q, _, _ := setupKafkaQueue(t, cluster, "orders-concurrent-receivers", queueTestTopic, queueTestOtherTopic)
	ctx := kafkaTestContext(t)
	const (
		messagesPerTopic  = 10
		receiversPerTopic = 2
	)
	expected := make(map[string]string, 2*messagesPerTopic)
	topics := []string{queueTestTopic, queueTestOtherTopic}
	for _, topic := range topics {
		for index := range messagesPerTopic {
			id := fmt.Sprintf("%s-%d", topic, index)
			expected[id] = topic
			assertNoKafkaError(t, q.Enqueue(ctx, topic, queue.Message{
				ID:      id,
				Payload: []byte(id),
			}))
		}
	}

	type receiveResult struct {
		topic string
		id    string
		err   error
	}
	results := make(chan receiveResult, len(expected))
	var wait sync.WaitGroup
	for receiver := range receiversPerTopic * len(topics) {
		topic := topics[receiver%len(topics)]
		wait.Add(1)
		go func() {
			defer wait.Done()
			for range messagesPerTopic / receiversPerTopic {
				delivery, err := q.Receive(ctx, topic)
				if err != nil {
					results <- receiveResult{topic: topic, err: err}
					return
				}
				if err := q.Ack(ctx, delivery.Receipt); err != nil {
					results <- receiveResult{topic: topic, id: delivery.Message.ID, err: err}
					return
				}
				results <- receiveResult{topic: topic, id: delivery.Message.ID}
			}
		}()
	}
	wait.Wait()
	close(results)

	seen := make(map[string]int, len(expected))
	for result := range results {
		assertNoKafkaError(t, result.err)
		if expected[result.id] != result.topic {
			t.Fatalf("message %q received from %q, want topic %q", result.id, result.topic, expected[result.id])
		}
		seen[result.id]++
	}
	if len(seen) != len(expected) {
		t.Fatalf("received %d unique messages, want %d", len(seen), len(expected))
	}
	for id, count := range seen {
		if count != 1 {
			t.Fatalf("message %q received %d times, want once", id, count)
		}
	}
}

func TestQueueAckCommitsContiguousPrefix(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	const group = "orders-contiguous-ack"
	q, _, _ := setupKafkaQueue(t, cluster, group, queueTestTopic)
	deliveries := make([]queue.Delivery, 3)
	for index := range deliveries {
		id := fmt.Sprintf("order-%d", index)
		assertNoKafkaError(t, q.Enqueue(kafkaTestContext(t), queueTestTopic, queue.Message{
			ID:      id,
			Payload: []byte(id),
		}))
		delivery, err := q.Receive(kafkaTestContext(t), queueTestTopic)
		assertNoKafkaError(t, err)
		deliveries[index] = delivery
	}

	assertNoKafkaError(t, q.Ack(kafkaTestContext(t), deliveries[2].Receipt))
	assertQueueCommitMissing(t, cluster, group, queueTestTopic, 0)

	assertNoKafkaError(t, q.Ack(kafkaTestContext(t), deliveries[0].Receipt))
	assertQueueCommitOffset(t, cluster, group, queueTestTopic, 0, 1)

	assertNoKafkaError(t, q.Ack(kafkaTestContext(t), deliveries[1].Receipt))
	assertQueueCommitOffset(t, cluster, group, queueTestTopic, 0, 3)
	assertKafkaErrorIs(t, q.Ack(kafkaTestContext(t), deliveries[0].Receipt), queue.ErrUnknownReceipt)
}

func TestQueueMultiPartitionAckAndRebalance(t *testing.T) {
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(2, queueTestTopic))
	assertNoKafkaError(t, err)
	t.Cleanup(cluster.Close)

	const group = "orders-multi-partition"
	q, adapter, _ := setupKafkaQueueWithAssignments(t, cluster, group, 2, queueTestTopic)
	producer, err := kgo.NewClient(
		kgo.SeedBrokers(cluster.ListenAddrs()...),
		kgo.RecordPartitioner(kgo.ManualPartitioner()),
	)
	assertNoKafkaError(t, err)
	t.Cleanup(producer.Close)
	ctx := kafkaTestContext(t)
	var deliveries [2][3]queue.Delivery
	for partition := range deliveries {
		for index := range deliveries[partition] {
			id := fmt.Sprintf("partition-%d-message-%d", partition, index)
			results := producer.ProduceSync(ctx, &kgo.Record{
				Topic:     queueTestTopic,
				Partition: int32(partition),
				Key:       []byte(id),
				Value:     []byte(id),
			})
			if len(results) == 0 {
				t.Fatal("ProduceSync() returned no result")
			}
			assertNoKafkaError(t, results[0].Err)
			delivery, err := q.Receive(ctx, queueTestTopic)
			assertNoKafkaError(t, err)
			if delivery.Message.ID != id {
				t.Fatalf("message ID = %q, want %q", delivery.Message.ID, id)
			}
			deliveries[partition][index] = delivery
		}
	}

	assertNoKafkaError(t, q.Ack(ctx, deliveries[1][2].Receipt))
	assertQueueCommitMissing(t, cluster, group, queueTestTopic, 0)
	assertQueueCommitMissing(t, cluster, group, queueTestTopic, 1)

	assertNoKafkaError(t, q.Ack(ctx, deliveries[0][0].Receipt))
	assertQueueCommitOffset(t, cluster, group, queueTestTopic, 0, 1)
	assertQueueCommitMissing(t, cluster, group, queueTestTopic, 1)

	assertNoKafkaError(t, q.Ack(ctx, deliveries[1][0].Receipt))
	assertQueueCommitOffset(t, cluster, group, queueTestTopic, 0, 1)
	assertQueueCommitOffset(t, cluster, group, queueTestTopic, 1, 1)

	assertNoKafkaError(t, q.Ack(ctx, deliveries[0][1].Receipt))
	assertQueueCommitOffset(t, cluster, group, queueTestTopic, 0, 2)
	assertQueueCommitOffset(t, cluster, group, queueTestTopic, 1, 1)

	assignment := map[string][]int32{queueTestTopic: {1}}
	adapter.onPartitionsRevoked(ctx, adapter.client, assignment)
	assertKafkaErrorIs(t, q.Ack(ctx, deliveries[1][1].Receipt), queue.ErrUnknownReceipt)
	adapter.onPartitionsAssigned(ctx, adapter.client, assignment)
	assertKafkaErrorIs(t, q.Ack(ctx, deliveries[1][1].Receipt), queue.ErrUnknownReceipt)
	assertQueueCommitOffset(t, cluster, group, queueTestTopic, 1, 1)
}

func TestQueueCommitFailureLeavesReceiptRetryable(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	const group = "orders-commit-retry"
	q, _, _ := setupKafkaQueue(t, cluster, group, queueTestTopic)
	assertNoKafkaError(t, q.Enqueue(kafkaTestContext(t), queueTestTopic, queue.Message{
		ID:      "retry-ack",
		Payload: []byte("value"),
	}))
	delivery, err := q.Receive(kafkaTestContext(t), queueTestTopic)
	assertNoKafkaError(t, err)

	fault := cluster.Fault(kfake.Fault{
		Keys:  []kmsg.Key{kmsg.OffsetCommit},
		Group: group,
		Err:   kerr.PolicyViolation,
		Count: 1,
	})
	t.Cleanup(fault.Remove)
	err = q.Ack(kafkaTestContext(t), delivery.Receipt)
	assertKafkaErrorContains(t, err, "kafka: commit queue offsets")
	assertKafkaErrorIs(t, err, kerr.PolicyViolation)
	assertQueueCommitMissing(t, cluster, group, queueTestTopic, 0)

	fault.Remove()
	assertNoKafkaError(t, q.Ack(kafkaTestContext(t), delivery.Receipt))
	assertQueueCommitOffset(t, cluster, group, queueTestTopic, 0, 1)
}

func TestQueueNackLeavesDeliveryUncommitted(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	const group = "orders-nack"
	q, _, _ := setupKafkaQueue(t, cluster, group, queueTestTopic)
	assertNoKafkaError(t, q.Enqueue(kafkaTestContext(t), queueTestTopic, queue.Message{
		ID:      "nack-once",
		Payload: []byte("value"),
	}))
	delivery, err := q.Receive(kafkaTestContext(t), queueTestTopic)
	assertNoKafkaError(t, err)

	assertKafkaErrorIs(t, q.Nack(kafkaTestContext(t), delivery.Receipt), ErrNackUnsupported)
	assertQueueCommitMissing(t, cluster, group, queueTestTopic, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = q.Receive(ctx, queueTestTopic)
	assertKafkaErrorIs(t, err, context.DeadlineExceeded)

	assertNoKafkaError(t, q.Ack(kafkaTestContext(t), delivery.Receipt))
	assertQueueCommitOffset(t, cluster, group, queueTestTopic, 0, 1)
}

func TestQueueRejectsUnknownAndRevokedReceipts(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	q, adapter, _ := setupKafkaQueue(t, cluster, "orders-revoked-receipt", queueTestTopic)
	assertNoKafkaError(t, q.Enqueue(kafkaTestContext(t), queueTestTopic, queue.Message{
		ID:      "revoked",
		Payload: []byte("value"),
	}))
	delivery, err := q.Receive(kafkaTestContext(t), queueTestTopic)
	assertNoKafkaError(t, err)

	assertKafkaErrorIs(t, q.Ack(kafkaTestContext(t), "unknown"), queue.ErrUnknownReceipt)
	assertKafkaErrorIs(t, q.Nack(kafkaTestContext(t), "unknown"), queue.ErrUnknownReceipt)

	adapter.onPartitionsRevoked(
		kafkaTestContext(t),
		adapter.client,
		map[string][]int32{queueTestTopic: {0}},
	)
	assertKafkaErrorIs(t, q.Ack(kafkaTestContext(t), delivery.Receipt), queue.ErrUnknownReceipt)
	assertKafkaErrorIs(t, q.Nack(kafkaTestContext(t), delivery.Receipt), queue.ErrUnknownReceipt)
}

func TestQueueCloseUnblocksReceiveAndPreservesProducer(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	const group = "orders-adapter-close"
	q, adapter, producer := setupKafkaQueue(t, cluster, group, queueTestTopic)
	consumer := adapter.client
	receiveStarted := make(chan struct{})
	receiveDone := make(chan error, 1)
	go func() {
		close(receiveStarted)
		_, err := q.Receive(kafkaTestContext(t), queueTestTopic)
		receiveDone <- err
	}()
	<-receiveStarted

	start := make(chan struct{})
	closeErrors := make(chan error, 4)
	var wait sync.WaitGroup
	for range 4 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			closeErrors <- q.Close(kafkaTestContext(t))
		}()
	}
	close(start)
	wait.Wait()
	close(closeErrors)
	for err := range closeErrors {
		assertNoKafkaError(t, err)
	}

	select {
	case err := <-receiveDone:
		assertKafkaErrorIs(t, err, queue.ErrClosed)
	case <-kafkaTestContext(t).Done():
		t.Fatal("Receive() remained blocked after queue Close()")
	}
	if !Queue().IsEmpty() {
		t.Fatal("Queue() still returns the closed adapter")
	}
	assertNativeClientClosed(t, consumer)
	assertNoKafkaError(t, Ping(kafkaTestContext(t)))

	_, err := cluster.WaitGroupInfo(kafkaTestContext(t), group, func(info *kfake.GroupInfo) bool {
		return info != nil && len(info.Members) == 0
	})
	assertNoKafkaError(t, err)
	result, err := Produce(kafkaTestContext(t), &kgo.Record{
		Topic: queueTestTopic,
		Value: []byte("producer-still-open"),
	})
	assertNoKafkaError(t, err)
	assertNoKafkaError(t, result.Err)
	if producer != requireKafkaClient(t) {
		t.Fatal("adapter Close() replaced the managed producer")
	}
	assertNoKafkaError(t, q.Close(kafkaTestContext(t)))
}

func TestQueueConcurrentOperationsAndClose(t *testing.T) {
	cluster := newKfakeCluster(t, queueTestTopic)
	q, adapter, _ := setupKafkaQueue(t, cluster, "orders-concurrent-close", queueTestTopic)
	ctx := kafkaTestContext(t)
	const (
		workers      = 4
		messagesPer  = 8
		messageCount = workers * messagesPer
	)

	enqueueErrors := make(chan error, messageCount)
	var enqueueWait sync.WaitGroup
	for worker := range workers {
		enqueueWait.Add(1)
		go func() {
			defer enqueueWait.Done()
			for index := range messagesPer {
				id := fmt.Sprintf("race-%d-%d", worker, index)
				err := q.Enqueue(ctx, queueTestTopic, queue.Message{
					ID:      id,
					Payload: []byte(id),
				})
				enqueueErrors <- err
			}
		}()
	}
	enqueueWait.Wait()
	close(enqueueErrors)
	for err := range enqueueErrors {
		assertNoKafkaError(t, err)
	}

	deliveries := make(chan queue.Delivery, messageCount)
	receiveErrors := make(chan error, messageCount)
	var receiveWait sync.WaitGroup
	for range workers {
		receiveWait.Add(1)
		go func() {
			defer receiveWait.Done()
			for range messagesPer {
				delivery, err := q.Receive(ctx, queueTestTopic)
				if err != nil {
					receiveErrors <- err
					return
				}
				deliveries <- delivery
				receiveErrors <- nil
			}
		}()
	}
	receiveWait.Wait()
	close(receiveErrors)
	close(deliveries)
	for err := range receiveErrors {
		assertNoKafkaError(t, err)
	}

	receipts := make([]string, 0, messageCount)
	seen := make(map[string]int, messageCount)
	for delivery := range deliveries {
		receipts = append(receipts, delivery.Receipt)
		seen[delivery.Message.ID]++
	}
	if len(seen) != messageCount {
		t.Fatalf("received %d unique messages, want %d", len(seen), messageCount)
	}
	for id, count := range seen {
		if count != 1 {
			t.Fatalf("message %q received %d times, want once", id, count)
		}
	}

	start := make(chan struct{})
	operationErrors := make(chan error, len(receipts)+2*workers+1)
	var operations sync.WaitGroup
	for _, receipt := range receipts {
		operations.Add(1)
		go func() {
			defer operations.Done()
			<-start
			operationErrors <- q.Ack(ctx, receipt)
		}()
	}
	for range workers {
		operations.Add(1)
		go func() {
			defer operations.Done()
			<-start
			err := q.Enqueue(ctx, queueTestTopic, queue.Message{
				ID:      "during-close",
				Payload: []byte("value"),
			})
			if err != nil && !errors.Is(err, queue.ErrClosed) {
				operationErrors <- err
				return
			}
			operationErrors <- nil
		}()
	}
	operations.Add(1)
	go func() {
		defer operations.Done()
		<-start
		_, err := q.Receive(ctx, queueTestTopic)
		operationErrors <- err
	}()
	for range workers {
		operations.Add(1)
		go func() {
			defer operations.Done()
			<-start
			operationErrors <- q.Close(ctx)
		}()
	}

	close(start)
	operations.Wait()
	close(operationErrors)
	for err := range operationErrors {
		if err == nil {
			continue
		}
		canceled := errors.Is(err, context.Canceled)
		unknownReceipt := errors.Is(err, queue.ErrUnknownReceipt)
		closed := errors.Is(err, queue.ErrClosed)
		if canceled || unknownReceipt || closed {
			continue
		}
		t.Fatalf("concurrent operation returned unexpected error: %v", err)
	}

	select {
	case <-adapter.pollDone:
	case <-ctx.Done():
		t.Fatal("queue poll goroutine did not stop after Close()")
	}
}

func setupKafkaQueue(
	t *testing.T,
	cluster *kfake.Cluster,
	group string,
	topics ...string,
) (queue.Queue, *queueAdapter, *kgo.Client) {
	t.Helper()
	return setupKafkaQueueWithAssignments(t, cluster, group, len(topics), topics...)
}

func setupKafkaQueueWithAssignments(
	t *testing.T,
	cluster *kfake.Cluster,
	group string,
	assignmentCount int,
	topics ...string,
) (queue.Queue, *queueAdapter, *kgo.Client) {
	t.Helper()
	isolateKafkaState(t)
	config := enabledKafkaConfig(cluster.ListenAddrs()...)
	config["queue"] = map[string]any{
		"group_id": group,
		"topics":   topics,
	}
	setKafkaConfig(t, config)
	assertNoKafkaError(t, configureKafka(t))

	q, ok := Queue().Get()
	if !ok {
		t.Fatal("Queue() returned no adapter")
	}
	adapter, ok := q.(*queueAdapter)
	if !ok {
		t.Fatalf("Queue() returned %T, want *queueAdapter", q)
	}
	_, err := cluster.WaitGroupInfo(kafkaTestContext(t), group, func(info *kfake.GroupInfo) bool {
		return queueGroupAssigned(info, assignmentCount)
	})
	assertNoKafkaError(t, err)
	return q, adapter, requireKafkaClient(t)
}

func queueGroupAssigned(info *kfake.GroupInfo, assignmentCount int) bool {
	if info == nil {
		return false
	}
	if info.State != "Stable" || len(info.Members) != 1 {
		return false
	}
	return info.NumAssigned() == assignmentCount
}

func assertQueueCommitMissing(t *testing.T, cluster *kfake.Cluster, group, topic string, partition int32) {
	t.Helper()
	if offset, ok := queueCommitOffset(cluster, group, topic, partition); ok {
		t.Fatalf("committed offset for %s[%d] = %d, want no commit", topic, partition, offset)
	}
}

func assertQueueCommitOffset(t *testing.T, cluster *kfake.Cluster, group, topic string, partition int32, want int64) {
	t.Helper()
	got, ok := queueCommitOffset(cluster, group, topic, partition)
	if !ok {
		t.Fatalf("group %q has no commit for %s[%d]", group, topic, partition)
	}
	if got != want {
		t.Fatalf("committed offset for %s[%d] = %d, want %d", topic, partition, got, want)
	}
}

func queueCommitOffset(cluster *kfake.Cluster, group, topic string, partition int32) (int64, bool) {
	info := cluster.GroupInfo(group)
	if info == nil {
		return 0, false
	}
	commit, ok := info.Commits[topic][partition]
	return commit.Offset, ok
}
