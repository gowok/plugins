# `kafka`

Producer-first Kafka plugin built on Franz-Go. It manages a producer and an
optional queue consumer, validates and pings each client during startup,
exposes synchronous production, and registers a bounded health check. Queue
binding into Gowok is always explicit.

## Installation

```bash
go get github.com/gowok/plugins/kafka
```

## Configuration

Register the plugin with Gowok:

```go
func main() {
	gowok.Get().
		Configures(
			kafka.Configure(&kafka.ConfigureInput{
				OnError: func(err error) {
					slog.Error("kafka configuration failed", "error", err)
				},
			}),
		).
		Run()
}
```

```yaml
kafka:
  enabled: true
  brokers:
    - broker-1.example.com:9092
    - broker-2.example.com:9092
  client_id: orders-producer # optional; defaults to gowok-kafka
  tls:                       # optional
    ca_file: /etc/kafka/ca.pem
    cert_file: /etc/kafka/client.pem
    key_file: /etc/kafka/client.key
  sasl:                      # optional; requires tls
    mechanism: SCRAM-SHA-256  # PLAIN, SCRAM-SHA-256, or SCRAM-SHA-512
    username: orders-producer
    password: <secret>
  queue:                     # optional; enables the queue adapter
    group_id: orders-workers
    topics:
      - orders
      - payments
    offset_reset: earliest   # earliest (default) or latest
    buffer_per_topic: 64     # zero uses 64
```

Do not commit SASL credentials. Inject them from your deployment's secret
store. `cert_file` and `key_file` must be configured together for mutual TLS.

TLS uses normal certificate and hostname verification with TLS 1.2 as the
minimum. `ca_file` adds a PEM CA bundle to the system trust roots. SASL is
available only over TLS.

When `enabled` is true, at least one nonblank broker is required. Missing or
disabled configuration closes the previous managed client without calling
`OnError`. Invalid configuration, cleanup errors, and startup errors are
fail-closed: the old client is detached and no unusable replacement is
registered. Startup `Ping` is capped at five seconds. By default, errors are
logged with `slog`; use `ConfigureInput.OnError` to handle them in the
application.

The plugin does not register a Gowok stopped hook. The application owns
shutdown ordering.

## Native client access

`Client()` returns `some.Some[*kgo.Client]`. Use the native client for Franz-Go
features not wrapped by this plugin:

```go
client, ok := kafka.Client().Get()
if !ok {
	return kafka.ErrNotConfigured
}
```

The native client can also buffer asynchronous records with `Produce`. Call
`Flush` or `Close` to drain them.

## Produce

`Produce` synchronously writes one native record and returns the first Franz-Go
result:

```go
result, err := kafka.Produce(ctx, &kgo.Record{
	Topic: "orders",
	Key:   []byte("order-123"),
	Value: []byte(`{"status":"created"}`),
})
if err != nil {
	return err
}
if result.Err != nil {
	return result.Err
}
```

Transport/setup errors are returned as `err`. Broker delivery failures are in
`result.Err`. A nil record returns `ErrNilRecord`; a missing client returns
`ErrNotConfigured`. An already-canceled context is checked first.

## Queue adapter

The optional `queue` configuration starts a second Franz-Go client in the
configured consumer group. Auto-commit is disabled. `kafka.Queue()` exposes the
adapter, but `Configure` never registers it with Gowok's queue registry.

Bind it manually after every successful configuration:

```go
import (
	"github.com/gowok/gowok/queue"
	"github.com/gowok/plugins/kafka"
)

q, ok := kafka.Queue().Get()
if !ok {
	return kafka.ErrNotConfigured
}
queue.Register("kafka", q)
// Or intentionally: queue.Register("default", q)
```

A named registration such as `"kafka"` leaves the default queue unchanged. The
registry has no unregister operation. Reconfiguration closes the old adapter
but does not update existing registrations, so rebind the name to the new
`kafka.Queue()` value. Until then, the old registration remains and returns
`queue.ErrClosed`. The same caveat applies after a direct adapter `Close` or a
package `Close`.

Queue configuration requires a nonblank `group_id` and at least one unique,
nonblank topic. `offset_reset` accepts `earliest` or `latest`; it applies only
when the group has no committed offset for a partition. The default is
`earliest`. `buffer_per_topic` must not be negative; zero selects the default
bounded buffer of 64 deliveries per topic.

`Enqueue` maps `queue.Message.ID` to the Kafka key, `Payload` to the value, and
`CreatedAt` to the record timestamp. `Receive` maps these fields back and returns
an opaque receipt for `Ack`. A nil payload is a Kafka tombstone, not an empty
message. Kafka headers are lossy through `queue.Message.Headers`: repeated
headers collapse to the last value for each key, header order is lost, and
binary header values become Go strings that may not be valid text.

`Ack` synchronously commits the contiguous acknowledged prefix for each
partition. An out-of-order `Ack` does not commit past an earlier unacknowledged
delivery; filling the gap advances the frontier. A failed commit leaves the
receipt retryable. Each advancing `Ack` performs a broker commit, so this
correctness boundary adds latency and can limit throughput.

`Nack` returns `ErrNackUnsupported`. It neither commits nor requeues the
delivery, and the receipt remains available for a later `Ack`. Unknown,
committed, or rebalance-invalidated receipts return `queue.ErrUnknownReceipt`.

Delivery is at-least-once. A crash, lost commit response, rebalance, or retry
can duplicate a delivery even when the same consumer group is reused. Use
idempotent processing or application-level deduplication. Kafka preserves
ordering only within a partition; the adapter provides no global, cross-topic,
or cross-consumer ordering guarantee.

Consumer-group assignment is asynchronous. Successful configuration means
both clients answered `Ping`, not that partitions are assigned or caught up.
`Receive` can block while assignment is pending. Rebalances invalidate receipts
for partitions this adapter no longer owns.

Stop enqueue, receive, and acknowledgement work before shutdown. Calling the
adapter's `Close` directly stops its poller, leaves the group, and closes only
the consumer; the managed producer remains usable. Package `kafka.Close` closes
the queue adapter first, then flushes or aborts and closes the producer.

## Flush, Ping, and Close

```go
if err := kafka.Flush(ctx); err != nil {
	return err
}
if err := kafka.Ping(ctx); err != nil {
	return err
}
```

- `Flush` waits for records already buffered in the native client. It does not
  create records or stop later production.
- `Ping` checks broker connectivity and caps its work at five seconds or the
  caller's earlier deadline.
- `Close` detaches the client immediately, then flushes for at most ten seconds
  or the caller's earlier deadline. If flushing fails, it aborts buffered
  records with a five-second cleanup bound, always closes the native client,
  and returns joined errors. Calling `Close` again is safe.

Stop application producers before closing the client. A typical explicit
shutdown path is:

```go
shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
defer cancel()
if err := kafka.Close(shutdownCtx); err != nil {
	slog.Error("kafka shutdown failed", "error", err)
}
```

`Configure` and `Close` are serialized. Reconfiguration closes the old client
before validating and starting the replacement.

## Health check

```text
http://<host>/health/kafka
```

The endpoint returns `{"status":"UP"}` when the managed producer and, when
configured, the queue consumer both answer `Ping`; otherwise it returns
`{"status":"DOWN"}`. Health checks connectivity, not consumer assignment or
lag. It remains registered after `Close`, so health continues to report `DOWN`
until a later successful configuration.

## Ordering and delivery guarantees

Kafka orders records only within a partition. Records sent to different
partitions have no global order. Use a stable key to keep related records on
the same partition, set `Record.Partition` explicitly when required, and
serialize calls whose submission order matters.

The client uses all-ISR acknowledgements and idempotent production. This
preserves per-partition ordering and deduplicates Franz-Go's own retries, but
it does not make application processing exactly-once. There are no
transactions in this plugin.

Delivery is at-least-once from an application retry perspective. A timeout,
cancellation, lost response, or process crash can leave the broker's outcome
unknown. Retrying may duplicate a record that was already committed. Use
idempotent consumers or application-level deduplication where duplicates are
not acceptable.

An already-canceled `Produce` context returns immediately. Once an idempotent
record is in flight, Franz-Go waits for its known outcome rather than allowing
cancellation to break its sequence guarantees. Even when an error is
returned, the broker might have committed the record; do not treat every error
as proof that nothing was written.

## Broker, topic, and ACL responsibilities

The application and deployment must provide:

- Reachable bootstrap brokers, DNS, firewall rules, and any required load
  balancer configuration.
- Valid TLS trust material, client certificates, and SASL credentials.
- Pre-created topics with suitable partition counts, replication factors, and
  broker settings such as `min.insync.replicas`. Automatic topic creation is
  disabled in the client.
- Topic ACLs permitting metadata access and record production. When the queue
  adapter is enabled, also permit reads on its configured topics and the group
  permissions needed to fetch and commit offsets. Exact ACL names depend on
  the Kafka version and authorizer. Depending on the authorization setup,
  idempotent production can also require `IDEMPOTENT_WRITE` on the cluster.

This plugin performs no topic administration and creates no topics or schemas.
Topics must already exist because automatic topic creation is disabled. The
queue adapter joins only its configured consumer group and commits acknowledged
offsets; it does not administer groups or run application workers.
