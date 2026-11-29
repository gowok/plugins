package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gowok/gowok"
	"github.com/gowok/gowok/queue"
	"github.com/ngamux/ngamux"
	"github.com/twmb/franz-go/pkg/kfake"
	kgo "github.com/twmb/franz-go/pkg/kgo"
)

const (
	testTopic   = "gowok-plugin-test"
	testTimeout = 10 * time.Second
)

func TestConfigureStartsClient(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	if !gowok.Queue().IsEmpty() {
		t.Fatal("default queue registry was already populated")
	}

	assertNoKafkaError(t, configureKafka(t))
	client := requireKafkaClient(t)
	assertNoKafkaError(t, Ping(kafkaTestContext(t)))
	if client.OptValue(kgo.ClientID) != defaultClientID {
		t.Fatalf("ClientID = %#v, want %q", client.OptValue(kgo.ClientID), defaultClientID)
	}
	if !Queue().IsEmpty() {
		t.Fatal("producer-only Configure() exposed a queue adapter")
	}
	if adapter := loadState().queue; adapter != nil && adapter.client != nil {
		t.Fatal("producer-only Configure() started a consumer client")
	}
	if !gowok.Queue().IsEmpty() {
		t.Fatal("Configure() replaced the default queue registration")
	}
}

func TestConfigureQueueLifecycleAndManualBinding(t *testing.T) {
	firstCluster := newKfakeCluster(t, testTopic)
	secondCluster := newKfakeCluster(t, testTopic)
	setupKafka(t, firstCluster.ListenAddrs()...)
	setKafkaConfig(t, queueKafkaConfig(firstCluster.ListenAddrs(), "orders-first", testTopic))
	assertNoKafkaError(t, configureKafka(t))
	first := requireKafkaQueue(t)
	firstAdapter := first.(*queueAdapter)
	firstProducer := requireKafkaClient(t)
	firstConsumer := firstAdapter.client
	assertNoKafkaError(t, Ping(kafkaTestContext(t)))
	assertNoKafkaError(t, pingManagedClient(kafkaTestContext(t), firstConsumer))

	queue.Register("kafka", first)
	bound, ok := gowok.Queue("kafka").Get()
	if !ok || bound != first {
		t.Fatal("manual queue.Register(\"kafka\", q) did not bind the adapter")
	}
	if !gowok.Queue().IsEmpty() {
		t.Fatal("named queue registration replaced the default queue")
	}

	setKafkaConfig(t, queueKafkaConfig(secondCluster.ListenAddrs(), "orders-second", testTopic))
	assertNoKafkaError(t, configureKafka(t))
	second := requireKafkaQueue(t)
	if second == first {
		t.Fatal("Configure() reused the previous queue adapter")
	}
	if Queue().IsEmpty() {
		t.Fatal("Queue() lost the replacement adapter")
	}
	assertNativeClientClosed(t, firstProducer)
	assertNativeClientClosed(t, firstConsumer)
	_, err := first.Receive(kafkaTestContext(t), testTopic)
	assertKafkaErrorIs(t, err, queue.ErrClosed)

	bound, ok = gowok.Queue("kafka").Get()
	if !ok || bound != first {
		t.Fatal("Configure() rebound the named queue without explicit registration")
	}
	_, err = bound.Receive(kafkaTestContext(t), testTopic)
	assertKafkaErrorIs(t, err, queue.ErrClosed)

	queue.Register("kafka", second)
	bound, ok = gowok.Queue("kafka").Get()
	if !ok || bound != second {
		t.Fatal("explicit rebind did not replace the closed queue registration")
	}
	assertNoKafkaError(t, first.Close(kafkaTestContext(t)))
	current, ok := Queue().Get()
	if !ok || current != second {
		t.Fatal("closing the old adapter cleared the current replacement")
	}
	assertNoKafkaError(t, pingManagedClient(kafkaTestContext(t), second.(*queueAdapter).client))
}

func TestConfigureInvalidQueueConfigClosesPreviousQueue(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	setKafkaConfig(t, queueKafkaConfig(cluster.ListenAddrs(), "orders-invalid", testTopic))
	assertNoKafkaError(t, configureKafka(t))
	q := requireKafkaQueue(t)
	adapter := q.(*queueAdapter)
	producer := requireKafkaClient(t)
	consumer := adapter.client

	config := queueKafkaConfig(cluster.ListenAddrs(), " ", testTopic)
	setKafkaConfig(t, config)
	err := configureKafka(t)
	assertKafkaErrorContains(t, err, "kafka: queue group_id is required")
	if !Client().IsEmpty() {
		t.Fatal("failed reconfiguration left a producer registered")
	}
	if !Queue().IsEmpty() {
		t.Fatal("failed reconfiguration left a queue registered")
	}
	assertNativeClientClosed(t, producer)
	assertNativeClientClosed(t, consumer)
	_, err = q.Receive(kafkaTestContext(t), testTopic)
	assertKafkaErrorIs(t, err, queue.ErrClosed)
}

func TestPackageCloseClosesQueueAndProducer(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	setKafkaConfig(t, queueKafkaConfig(cluster.ListenAddrs(), "orders-package-close", testTopic))
	assertNoKafkaError(t, configureKafka(t))
	q := requireKafkaQueue(t)
	adapter := q.(*queueAdapter)
	producer := requireKafkaClient(t)
	consumer := adapter.client

	assertNoKafkaError(t, Close(kafkaTestContext(t)))
	if !Client().IsEmpty() {
		t.Fatal("Close() left the producer registered")
	}
	if !Queue().IsEmpty() {
		t.Fatal("Close() left the queue registered")
	}
	assertNativeClientClosed(t, producer)
	assertNativeClientClosed(t, consumer)
	_, err := q.Receive(kafkaTestContext(t), testTopic)
	assertKafkaErrorIs(t, err, queue.ErrClosed)
}

func TestConfigureStartupFailureLeavesNoClient(t *testing.T) {
	cluster := newKfakeCluster(t)
	setupKafka(t, cluster.ListenAddrs()...)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := configureKafkaWithContext(ctx)
	assertKafkaErrorIs(t, err, context.Canceled)
	if !Client().IsEmpty() {
		t.Fatal("Configure() registered a client after startup failure")
	}
}

func TestConfigureDefaultErrorHandler(t *testing.T) {
	setupKafka(t)
	Configure(nil)(kafkaTestContext(t))
	if !Client().IsEmpty() {
		t.Fatal("Configure() registered a client from missing config")
	}
}

func TestConfigureMissingOrDisabledClosesPreviousClientSilently(t *testing.T) {
	tests := []struct {
		name   string
		config map[string]any
	}{
		{name: "missing"},
		{name: "disabled", config: map[string]any{"enabled": false}},
	}

	for _, tt := range tests {
		runDisabledConfigureCase(t, tt)
	}
}

type disabledConfigureCase struct {
	name   string
	config map[string]any
}

func runDisabledConfigureCase(t *testing.T, tt disabledConfigureCase) {
	t.Helper()
	t.Run(tt.name, func(t *testing.T) {
		cluster := newKfakeCluster(t, testTopic)
		setupKafka(t, cluster.ListenAddrs()...)
		assertNoKafkaError(t, configureKafka(t))
		previous := requireKafkaClient(t)

		setKafkaConfig(t, tt.config)
		var gotErr error
		Configure(&ConfigureInput{OnError: func(err error) { gotErr = err }})(kafkaTestContext(t))

		assertNoKafkaError(t, gotErr)
		if !Client().IsEmpty() {
			t.Fatal("Configure() left a client registered after missing or disabled config")
		}
		assertNativeClientClosed(t, previous)
	})
}

func TestConfigureReplacesPreviousClient(t *testing.T) {
	firstCluster := newKfakeCluster(t, testTopic)
	secondCluster := newKfakeCluster(t, testTopic)
	setupKafka(t, firstCluster.ListenAddrs()...)
	assertNoKafkaError(t, configureKafka(t))
	previous := requireKafkaClient(t)

	setKafkaConfig(t, enabledKafkaConfig(secondCluster.ListenAddrs()...))
	assertNoKafkaError(t, configureKafka(t))
	current := requireKafkaClient(t)

	if current == previous {
		t.Fatal("Configure() reused the previous client instead of replacing it")
	}
	assertNativeClientClosed(t, previous)
	assertNoKafkaError(t, Ping(kafkaTestContext(t)))
}

func TestConfigureInvalidConfigFailsClosed(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	assertNoKafkaError(t, configureKafka(t))
	previous := requireKafkaClient(t)

	setKafkaConfig(t, map[string]any{"enabled": true, "brokers": []string{" "}})
	err := configureKafka(t)
	assertKafkaErrorContains(t, err, "kafka: broker 0 is blank")
	if !Client().IsEmpty() {
		t.Fatal("Configure() kept the previous client after invalid reconfiguration")
	}
	assertNativeClientClosed(t, previous)
}

func TestCloseGracefullyFlushes(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	assertNoKafkaError(t, configureKafka(t))
	client := requireKafkaClient(t)
	ctx := kafkaTestContext(t)
	var promise kgo.FirstErrPromise
	client.Produce(ctx, &kgo.Record{Topic: testTopic, Value: []byte("buffered")}, promise.Promise())

	assertNoKafkaError(t, Close(ctx))
	assertNoKafkaError(t, promise.Err())
	if !Client().IsEmpty() {
		t.Fatal("Close() left the client registered")
	}
	assertNativeClientClosed(t, client)
	partition := cluster.PartitionInfo(testTopic, 0)
	if partition == nil || partition.HighWatermark != 1 {
		t.Fatalf("partition after Close() = %#v, want one flushed record", partition)
	}
}

func TestCloseForcedAbortsBufferedRecords(t *testing.T) {
	cluster := newKfakeCluster(t)
	setupKafka(t, cluster.ListenAddrs()...)
	assertNoKafkaError(t, configureKafka(t))
	client := requireKafkaClient(t)
	client.Produce(
		kafkaTestContext(t),
		&kgo.Record{Topic: "missing-topic", Value: []byte("buffered")},
		func(*kgo.Record, error) {},
	)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	assertKafkaErrorIs(t, client.Flush(canceledCtx), context.Canceled)
	assertKafkaErrorIs(t, Close(canceledCtx), context.Canceled)
	if !Client().IsEmpty() {
		t.Fatal("forced Close() left the client registered")
	}
	assertNativeClientClosed(t, client)
}

func TestCloseWithoutClient(t *testing.T) {
	setupKafka(t)
	ctx := kafkaTestContext(t)
	assertNoKafkaError(t, Close(ctx))
	assertNoKafkaError(t, Close(ctx))
}

func TestConfigureAndCloseAreSerialized(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	start := make(chan struct{})
	errs := make(chan error, 8)
	var wait sync.WaitGroup
	for range 4 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			errs <- configureKafkaWithContext(ctx)
		}()
	}
	for range 4 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			errs <- Close(ctx)
		}()
	}

	close(start)
	wait.Wait()
	close(errs)
	for err := range errs {
		assertNoKafkaError(t, err)
	}

	assertNoKafkaError(t, Close(ctx))
	if !Client().IsEmpty() {
		t.Fatal("Client() returned a client after final Close()")
	}
}

func newKfakeCluster(t *testing.T, topics ...string) *kfake.Cluster {
	t.Helper()
	opts := []kfake.Opt{kfake.NumBrokers(1)}
	if len(topics) > 0 {
		opts = append(opts, kfake.SeedTopics(1, topics...))
	}
	cluster, err := kfake.NewCluster(opts...)
	assertNoKafkaError(t, err)
	t.Cleanup(cluster.Close)
	return cluster
}

func setupKafka(t *testing.T, brokers ...string) {
	t.Helper()
	isolateKafkaState(t)
	setKafkaConfig(t, enabledKafkaConfig(brokers...))
}

func isolateKafkaState(t *testing.T) {
	t.Helper()
	closeKafkaQuietly()
	t.Cleanup(closeKafkaQuietly)
}

func closeKafkaQuietly() {
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	_ = Close(ctx)
}

func setKafkaConfig(t *testing.T, value map[string]any) {
	t.Helper()
	configMap := gowok.Config.Map()
	previous, existed := configMap[plugin]
	configMap[plugin] = value
	t.Cleanup(func() {
		restoreKafkaConfig(configMap, previous, existed)
	})
}

func restoreKafkaConfig(configMap map[string]any, previous any, existed bool) {
	if !existed {
		delete(configMap, plugin)
		return
	}
	configMap[plugin] = previous
}

func enabledKafkaConfig(brokers ...string) map[string]any {
	return map[string]any{
		"enabled": true,
		"brokers": brokers,
	}
}

func queueKafkaConfig(brokers []string, group string, topics ...string) map[string]any {
	config := enabledKafkaConfig(brokers...)
	config["queue"] = map[string]any{
		"group_id": group,
		"topics":   topics,
	}
	return config
}

func kafkaTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	t.Cleanup(cancel)
	return ctx
}

func configureKafka(t *testing.T) error {
	t.Helper()
	return configureKafkaWithContext(kafkaTestContext(t))
}

func configureKafkaWithContext(ctx context.Context) error {
	var configureErr error
	Configure(&ConfigureInput{OnError: func(err error) { configureErr = err }})(ctx)
	return configureErr
}

func requireKafkaClient(t *testing.T) *kgo.Client {
	t.Helper()
	client, ok := Client().Get()
	if !ok || client == nil {
		t.Fatal("Client() returned no managed client")
	}
	return client
}

func requireKafkaQueue(t *testing.T) queue.Queue {
	t.Helper()
	q, ok := Queue().Get()
	if !ok {
		t.Fatal("Queue() returned no managed adapter")
	}
	return q
}

func assertNoKafkaError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func assertKafkaErrorIs(t *testing.T, err error, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want errors.Is(_, %v)", err, want)
	}
}

func assertNativeClientClosed(t *testing.T, client *kgo.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := client.Ping(ctx); err == nil {
		t.Fatal("native client still responds after managed Close()")
	}
}

type kafkaHealthResponse struct {
	Status string `json:"status"`
}

func TestKafkaHealthUpAndDownAfterClose(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic)
	setupKafka(t, cluster.ListenAddrs()...)
	assertNoKafkaError(t, configureKafka(t))

	if got := requestKafkaHealth(t); got.Status != "UP" {
		t.Fatalf("health status = %q, want UP", got.Status)
	}
	assertNoKafkaError(t, Close(kafkaTestContext(t)))
	if got := requestKafkaHealth(t); got.Status != "DOWN" {
		t.Fatalf("health status after Close() = %q, want DOWN", got.Status)
	}
}

func TestKafkaHealthDownWithoutClient(t *testing.T) {
	setupKafka(t)
	status, ok := healthFunc()().(ngamux.Map)
	if !ok {
		t.Fatal("healthFunc() did not return ngamux.Map")
	}
	if status["status"] != "DOWN" {
		t.Fatalf("health status = %#v, want DOWN", status["status"])
	}
}

func requestKafkaHealth(t *testing.T) kafkaHealthResponse {
	t.Helper()
	previousMux := gowok.Web.HttpServeMux
	gowok.Web.HttpServeMux = ngamux.NewHttpServeMux()
	t.Cleanup(func() { gowok.Web.HttpServeMux = previousMux })
	gowok.Health.Configure()

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/health/kafka", nil)
	gowok.Web.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("health HTTP status = %d, want %d", response.Code, http.StatusOK)
	}

	var result kafkaHealthResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode health response: %v", err)
	}
	return result
}
