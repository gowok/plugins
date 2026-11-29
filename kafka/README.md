# `kafka`

Producer-first Kafka plugin built on Franz-Go. It manages one native client,
validates and pings it during startup, exposes synchronous production, and
registers a bounded health check.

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

The endpoint returns `{"status":"UP"}` when public `Ping` succeeds and
`{"status":"DOWN"}` otherwise. It remains registered after `Close`, so health
continues to report `DOWN` until a later successful configuration.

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
- Topic ACLs permitting metadata access and record production. Depending on
  the Kafka version and authorization setup, idempotent production can also
  require `IDEMPOTENT_WRITE` on the cluster.

This plugin performs no topic administration and creates no topics, queues,
or schemas. It also does not manage consumer groups, offsets, or consumer
workers. Consumers are deferred from the v1 managed API.
