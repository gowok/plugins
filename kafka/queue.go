package kafka

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gowok/gowok/queue"
	kgo "github.com/twmb/franz-go/pkg/kgo"
)

const (
	defaultQueueBufferPerTopic = 64
	queueShutdownTimeout       = 5 * time.Second
)

var (
	ErrNackUnsupported = errors.New("kafka: nack unsupported; delivery remains uncommitted")
	ErrUnknownTopic    = errors.New("kafka: unknown queue topic")
	errQueueStopped    = errors.New("kafka: queue consumer stopped")
)

type queuePartition struct {
	topic     string
	partition int32
}

type receiptData struct {
	nonce       string
	topic       string
	partition   int32
	offset      int64
	leaderEpoch int32
	deliveryID  uint64
}

type queueReceipt struct {
	encoded     string
	partition   queuePartition
	offset      int64
	leaderEpoch int32
	deliveryID  uint64
	generation  uint64
	acked       bool
}

type partitionState struct {
	generation uint64
	receipts   []*queueReceipt
	frontier   int
}

type queueDelivery struct {
	message queue.Message
	receipt string
}

type queueCommit struct {
	partition queuePartition
	state     *partitionState
	count     int
	record    *kgo.Record
}

type queueAdapter struct {
	mu sync.Mutex

	producer *kgo.Client
	client   *kgo.Client
	nonce    string
	channels map[string]chan queueDelivery

	receipts       map[string]*queueReceipt
	partitions     map[queuePartition]*partitionState
	generations    map[queuePartition]uint64
	nextDeliveryID uint64
	nextGeneration uint64
	closed         bool
	closeErr       error
	done           chan struct{}
	closedDone     chan struct{}
	ctx            context.Context
	cancel         context.CancelFunc
	pollDone       chan struct{}
	pollErr        error
	commitMu       sync.Mutex
}

var _ queue.Queue = (*queueAdapter)(nil)

func newQueueAdapter(config QueueConfig, producer *kgo.Client) (*queueAdapter, error) {
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return nil, fmt.Errorf("kafka: create queue nonce: %w", err)
	}

	bufferSize := config.BufferPerTopic
	if bufferSize == 0 {
		bufferSize = defaultQueueBufferPerTopic
	}
	channels := make(map[string]chan queueDelivery, len(config.Topics))
	for _, topic := range config.Topics {
		channels[topic] = make(chan queueDelivery, bufferSize)
	}

	return &queueAdapter{
		producer:    producer,
		nonce:       base64.RawURLEncoding.EncodeToString(nonceBytes),
		channels:    channels,
		receipts:    make(map[string]*queueReceipt),
		partitions:  make(map[queuePartition]*partitionState),
		generations: make(map[queuePartition]uint64),
		done:        make(chan struct{}),
		closedDone:  make(chan struct{}),
	}, nil
}

func (q *queueAdapter) start(client *kgo.Client) {
	q.mu.Lock()
	if q.closed || q.client != nil {
		q.mu.Unlock()
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	q.ctx = ctx
	q.cancel = cancel
	q.client = client
	q.pollDone = make(chan struct{})
	q.mu.Unlock()

	go q.poll(client, ctx)
}

func (q *queueAdapter) Enqueue(ctx context.Context, topic string, message queue.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !q.hasTopic(topic) {
		return ErrUnknownTopic
	}

	q.mu.Lock()
	closed := q.closed
	producer := q.producer
	q.mu.Unlock()
	if closed {
		return queue.ErrClosed
	}

	headers := make([]kgo.RecordHeader, 0, len(message.Headers))
	for key, value := range message.Headers {
		headers = append(headers, kgo.RecordHeader{Key: key, Value: []byte(value)})
	}
	record := &kgo.Record{
		Topic:     topic,
		Value:     message.Payload,
		Headers:   headers,
		Timestamp: message.CreatedAt,
	}
	if message.ID != "" {
		record.Key = []byte(message.ID)
	}

	results := producer.ProduceSync(ctx, record)
	if len(results) == 0 {
		return errEmptyProduceResult
	}
	return results[0].Err
}

func (q *queueAdapter) Receive(ctx context.Context, topic string) (queue.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return queue.Delivery{}, err
	}

	q.mu.Lock()
	channel, known := q.channels[topic]
	closed := q.closed
	done := q.done
	pollDone := q.pollDone
	q.mu.Unlock()
	if !known {
		return queue.Delivery{}, ErrUnknownTopic
	}
	if closed {
		return queue.Delivery{}, queue.ErrClosed
	}

	for {
		select {
		case <-ctx.Done():
			return queue.Delivery{}, ctx.Err()
		case <-done:
			return queue.Delivery{}, queue.ErrClosed
		case <-pollDone:
			return queue.Delivery{}, q.stoppedError()
		case delivery := <-channel:
			if q.validDelivery(delivery.receipt) {
				return queue.Delivery{Message: delivery.message, Receipt: delivery.receipt}, nil
			}
		}
	}
}

func (q *queueAdapter) Ack(ctx context.Context, receipt string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := q.decodeReceipt(receipt); !ok {
		return queue.ErrUnknownReceipt
	}

	q.commitMu.Lock()
	defer q.commitMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	targets, ok := q.markAcknowledged(receipt)
	if !ok {
		return queue.ErrUnknownReceipt
	}
	if len(targets) == 0 {
		return nil
	}

	records := make([]*kgo.Record, 0, len(targets))
	for _, target := range targets {
		records = append(records, target.record)
	}
	commitCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(q.ctx, cancel)
	commitErr := q.client.CommitRecords(commitCtx, records...)
	stop()
	cancel()
	if commitErr != nil {
		return fmt.Errorf("kafka: commit queue offsets: %w", commitErr)
	}

	q.removeCommitted(targets)
	return nil
}

func (q *queueAdapter) Nack(ctx context.Context, receipt string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := q.decodeReceipt(receipt); !ok {
		return queue.ErrUnknownReceipt
	}

	q.mu.Lock()
	_, ok := q.receipts[receipt]
	closed := q.closed
	q.mu.Unlock()
	if closed || !ok {
		return queue.ErrUnknownReceipt
	}
	return ErrNackUnsupported
}

func (q *queueAdapter) Close(ctx context.Context) error {
	q.mu.Lock()
	if q.closed {
		done := q.closedDone
		q.mu.Unlock()
		if err := waitForSignal(ctx, done); err != nil {
			return err
		}
		return q.closeResult()
	}

	q.closed = true
	close(q.done)
	cancel := q.cancel
	client := q.client
	pollDone := q.pollDone
	q.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	clearCurrentQueue(q)

	err := q.shutdown(ctx, client, pollDone)
	q.clearState()

	q.mu.Lock()
	q.closeErr = err
	close(q.closedDone)
	q.mu.Unlock()
	return err
}

func (q *queueAdapter) poll(client *kgo.Client, ctx context.Context) {
	defer close(q.pollDone)

	for {
		fetches := client.PollRecords(ctx, 1)
		q.dispatch(ctx, fetches)

		err := fetches.Err()
		if err == nil {
			continue
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		if errors.Is(err, kgo.ErrClientClosed) || q.isClosed() {
			return
		}
		q.setPollErr(fmt.Errorf("kafka: queue poll failed: %w", err))
		return
	}
}

func (q *queueAdapter) dispatch(ctx context.Context, fetches kgo.Fetches) {
	for _, fetch := range fetches {
		for _, topic := range fetch.Topics {
			for _, partition := range topic.Partitions {
				if !q.dispatchRecords(ctx, partition.Records) {
					return
				}
			}
		}
	}
}

func (q *queueAdapter) dispatchRecords(ctx context.Context, records []*kgo.Record) bool {
	for _, record := range records {
		delivery, ok := q.track(ctx, record)
		if !ok {
			return false
		}

		select {
		case <-ctx.Done():
			return false
		case q.channels[record.Topic] <- delivery:
		}
	}
	return true
}

func (q *queueAdapter) track(ctx context.Context, record *kgo.Record) (queueDelivery, bool) {
	q.commitMu.Lock()
	defer q.commitMu.Unlock()
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.closed || ctx.Err() != nil {
		return queueDelivery{}, false
	}
	key := queuePartition{topic: record.Topic, partition: record.Partition}
	generation, assigned := q.generations[key]
	if !assigned {
		return queueDelivery{}, false
	}
	if _, known := q.channels[record.Topic]; !known {
		return queueDelivery{}, false
	}

	q.nextDeliveryID++
	data := receiptData{
		nonce:       q.nonce,
		topic:       record.Topic,
		partition:   record.Partition,
		offset:      record.Offset,
		leaderEpoch: record.LeaderEpoch,
		deliveryID:  q.nextDeliveryID,
	}
	encoded := encodeReceipt(data)
	item := &queueReceipt{
		encoded:     encoded,
		partition:   key,
		offset:      record.Offset,
		leaderEpoch: record.LeaderEpoch,
		deliveryID:  data.deliveryID,
		generation:  generation,
	}
	state := q.partitions[key]
	if state == nil || state.generation != generation {
		state = &partitionState{
			generation: generation,
			receipts:   make([]*queueReceipt, 0),
		}
		q.partitions[key] = state
	}
	state.receipts = append(state.receipts, item)
	q.receipts[encoded] = item

	return queueDelivery{
		message: queue.Message{
			ID:        string(record.Key),
			Payload:   record.Value,
			Headers:   headerMap(record.Headers),
			CreatedAt: record.Timestamp,
		},
		receipt: encoded,
	}, true
}

func (q *queueAdapter) onPartitionsAssigned(
	_ context.Context,
	_ *kgo.Client,
	assignments map[string][]int32,
) {
	q.assignPartitions(queuePartitionKeys(assignments))
}

func (q *queueAdapter) onPartitionsRevoked(
	_ context.Context,
	_ *kgo.Client,
	assignments map[string][]int32,
) {
	q.invalidatePartitions(queuePartitionKeys(assignments))
}

func (q *queueAdapter) onPartitionsLost(
	_ context.Context,
	_ *kgo.Client,
	assignments map[string][]int32,
) {
	q.invalidatePartitions(queuePartitionKeys(assignments))
}

func (q *queueAdapter) assignPartitions(partitions []queuePartition) {
	q.commitMu.Lock()
	defer q.commitMu.Unlock()
	q.mu.Lock()
	defer q.mu.Unlock()

	for _, partition := range partitions {
		q.invalidatePartitionLocked(partition)
		q.nextGeneration++
		q.generations[partition] = q.nextGeneration
	}
}

func (q *queueAdapter) invalidatePartitions(partitions []queuePartition) {
	q.commitMu.Lock()
	defer q.commitMu.Unlock()
	q.mu.Lock()
	defer q.mu.Unlock()

	// Removing receipts makes already-buffered deliveries stale; Receive drops them.
	for _, partition := range partitions {
		q.invalidatePartitionLocked(partition)
	}
}

func (q *queueAdapter) invalidatePartitionLocked(partition queuePartition) {
	state := q.partitions[partition]
	if state == nil {
		delete(q.generations, partition)
		return
	}

	for _, receipt := range state.receipts {
		delete(q.receipts, receipt.encoded)
	}
	delete(q.partitions, partition)
	delete(q.generations, partition)
}

func (q *queueAdapter) markAcknowledged(encoded string) ([]queueCommit, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.closed {
		return nil, false
	}
	receipt, ok := q.receipts[encoded]
	if !ok {
		return nil, false
	}
	generation, assigned := q.generations[receipt.partition]
	if !assigned || generation != receipt.generation {
		return nil, false
	}
	state := q.partitions[receipt.partition]
	if state == nil {
		return nil, false
	}

	receipt.acked = true
	for state.frontier < len(state.receipts) && state.receipts[state.frontier].acked {
		state.frontier++
	}
	return q.commitTargetsLocked(), true
}

func (q *queueAdapter) commitTargetsLocked() []queueCommit {
	targets := make([]queueCommit, 0, len(q.partitions))
	for partition, state := range q.partitions {
		if state.frontier == 0 {
			continue
		}

		last := state.receipts[state.frontier-1]
		targets = append(targets, queueCommit{
			partition: partition,
			state:     state,
			count:     state.frontier,
			record: &kgo.Record{
				Topic:       partition.topic,
				Partition:   partition.partition,
				Offset:      last.offset,
				LeaderEpoch: last.leaderEpoch,
			},
		})
	}
	return targets
}

func (q *queueAdapter) removeCommitted(targets []queueCommit) {
	q.mu.Lock()
	defer q.mu.Unlock()

	for _, target := range targets {
		state := q.partitions[target.partition]
		if state != target.state {
			continue
		}

		committed := state.receipts[:target.count]
		for _, receipt := range committed {
			delete(q.receipts, receipt.encoded)
		}
		clear(committed)
		state.receipts = state.receipts[target.count:]
		state.frontier = 0
	}
}

func (q *queueAdapter) decodeReceipt(encoded string) (receiptData, bool) {
	parts := strings.Split(encoded, ":")
	if len(parts) != 6 || parts[0] != q.nonce {
		return receiptData{}, false
	}

	topicBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return receiptData{}, false
	}
	partition, err := strconv.ParseInt(parts[2], 10, 32)
	if err != nil {
		return receiptData{}, false
	}
	offset, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return receiptData{}, false
	}
	leaderEpoch, err := strconv.ParseInt(parts[4], 10, 32)
	if err != nil {
		return receiptData{}, false
	}
	deliveryID, err := strconv.ParseUint(parts[5], 10, 64)
	if err != nil || deliveryID == 0 {
		return receiptData{}, false
	}

	return receiptData{
		nonce:       q.nonce,
		topic:       string(topicBytes),
		partition:   int32(partition),
		offset:      offset,
		leaderEpoch: int32(leaderEpoch),
		deliveryID:  deliveryID,
	}, true
}

func (q *queueAdapter) shutdown(ctx context.Context, client *kgo.Client, pollDone <-chan struct{}) error {
	waitErr := waitForPollStop(ctx, pollDone)
	if client == nil {
		return waitErr
	}

	leaveCtx, cancel := context.WithTimeout(ctx, queueShutdownTimeout)
	leaveErr := client.LeaveGroupContext(leaveCtx)
	cancel()

	var forceErr error
	if leaveErr != nil {
		forceErr = client.LeaveGroupContext(nil)
	}
	client.Close()
	return errors.Join(waitErr, leaveErr, forceErr)
}

func (q *queueAdapter) clearState() {
	q.mu.Lock()
	q.receipts = make(map[string]*queueReceipt)
	q.partitions = make(map[queuePartition]*partitionState)
	q.generations = make(map[queuePartition]uint64)
	q.nextDeliveryID = 0
	q.nextGeneration = 0

	channels := make([]chan queueDelivery, 0, len(q.channels))
	for _, channel := range q.channels {
		channels = append(channels, channel)
	}
	q.mu.Unlock()

	for _, channel := range channels {
		drainDeliveryChannel(channel)
	}
}

func (q *queueAdapter) hasTopic(topic string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	_, ok := q.channels[topic]
	return ok
}

func (q *queueAdapter) validDelivery(receipt string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	_, ok := q.receipts[receipt]
	return ok
}

func (q *queueAdapter) isClosed() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closed
}

func (q *queueAdapter) stoppedError() error {
	q.mu.Lock()
	closed := q.closed
	err := q.pollErr
	q.mu.Unlock()
	if closed {
		return queue.ErrClosed
	}
	if err != nil {
		return err
	}
	return errQueueStopped
}

func (q *queueAdapter) setPollErr(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.closed {
		q.pollErr = err
	}
}

func (q *queueAdapter) closeResult() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closeErr
}

func encodeReceipt(data receiptData) string {
	topic := base64.RawURLEncoding.EncodeToString([]byte(data.topic))
	return strings.Join(
		[]string{
			data.nonce,
			topic,
			strconv.FormatInt(int64(data.partition), 10),
			strconv.FormatInt(data.offset, 10),
			strconv.FormatInt(int64(data.leaderEpoch), 10),
			strconv.FormatUint(data.deliveryID, 10),
		},
		":",
	)
}

func headerMap(headers []kgo.RecordHeader) map[string]string {
	result := make(map[string]string, len(headers))
	for _, header := range headers {
		result[header.Key] = string(header.Value)
	}
	return result
}

func queuePartitionKeys(assignments map[string][]int32) []queuePartition {
	partitions := make([]queuePartition, 0)
	for topic, values := range assignments {
		for _, partition := range values {
			partitions = append(partitions, queuePartition{topic: topic, partition: partition})
		}
	}
	return partitions
}

func waitForPollStop(ctx context.Context, done <-chan struct{}) error {
	if done == nil {
		return nil
	}

	waitCtx, cancel := context.WithTimeout(ctx, queueShutdownTimeout)
	defer cancel()
	return waitForSignal(waitCtx, done)
}

func waitForSignal(ctx context.Context, done <-chan struct{}) error {
	if done == nil {
		return nil
	}

	select {
	case <-done:
		return nil
	default:
	}

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func drainDeliveryChannel(channel chan queueDelivery) {
	for {
		select {
		case <-channel:
		default:
			return
		}
	}
}
