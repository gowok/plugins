package kafka

import (
	"reflect"
	"strings"
	"testing"
)

func TestDecodeConfigFlatValues(t *testing.T) {
	setKafkaConfig(t, map[string]any{
		"enabled":   true,
		"brokers":   []string{"broker-1:9092", "broker-2:9092"},
		"client_id": "orders-producer",
		"tls": map[string]any{
			"ca_file":   "/etc/kafka/ca.pem",
			"cert_file": "/etc/kafka/client.pem",
			"key_file":  "/etc/kafka/client.key",
		},
		"sasl": map[string]any{
			"mechanism": "SCRAM-SHA-256",
			"username":  "orders",
			"password":  "secret",
		},
	})

	got, err := decodeConfig()
	assertNoKafkaError(t, err)

	want := Config{
		Enabled:  true,
		Brokers:  []string{"broker-1:9092", "broker-2:9092"},
		ClientID: "orders-producer",
		TLS: &TLSConfig{
			CAFile:   "/etc/kafka/ca.pem",
			CertFile: "/etc/kafka/client.pem",
			KeyFile:  "/etc/kafka/client.key",
		},
		SASL: &SASLConfig{
			Mechanism: "SCRAM-SHA-256",
			Username:  "orders",
			Password:  "secret",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decodeConfig() = %#v, want %#v", got, want)
	}
}

func TestDecodeConfigQueueValues(t *testing.T) {
	setKafkaConfig(t, map[string]any{
		"enabled": true,
		"brokers": []string{"broker:9092"},
		"queue": map[string]any{
			"group_id":         "orders-workers",
			"topics":           []string{"orders", "payments"},
			"offset_reset":     "latest",
			"buffer_per_topic": 32,
		},
	})

	got, err := decodeConfig()
	assertNoKafkaError(t, err)
	want := &QueueConfig{
		GroupID:        "orders-workers",
		Topics:         []string{"orders", "payments"},
		OffsetReset:    "latest",
		BufferPerTopic: 32,
	}
	if !reflect.DeepEqual(got.Queue, want) {
		t.Fatalf("decodeConfig().Queue = %#v, want %#v", got.Queue, want)
	}
}

func TestDecodeConfigMissing(t *testing.T) {
	setKafkaConfig(t, nil)

	got, err := decodeConfig()
	assertNoKafkaError(t, err)
	if !reflect.DeepEqual(got, Config{}) {
		t.Fatalf("decodeConfig() = %#v, want zero Config", got)
	}
}

func TestDecodeConfigRejectsInvalidType(t *testing.T) {
	setKafkaConfig(t, map[string]any{"enabled": "yes"})

	_, err := decodeConfig()
	assertKafkaErrorContains(t, err, "kafka: decode config")
}

func TestDecodeConfigRejectsInvalidQueueType(t *testing.T) {
	setKafkaConfig(t, map[string]any{
		"enabled": true,
		"brokers": []string{"broker:9092"},
		"queue":   map[string]any{"topics": "orders"},
	})

	_, err := decodeConfig()
	assertKafkaErrorContains(t, err, "kafka: decode config")
}

func TestValidateQueueConfig(t *testing.T) {
	tests := []struct {
		name    string
		config  *QueueConfig
		wantErr string
	}{
		{name: "producer only"},
		{
			name: "valid defaults",
			config: &QueueConfig{
				GroupID: "orders-workers",
				Topics:  []string{"orders"},
			},
		},
		{
			name: "valid explicit values",
			config: &QueueConfig{
				GroupID:        "orders-workers",
				Topics:         []string{"orders", "payments"},
				OffsetReset:    "latest",
				BufferPerTopic: 1,
			},
		},
		{
			name:    "missing group ID",
			config:  &QueueConfig{Topics: []string{"orders"}},
			wantErr: "kafka: queue group_id is required",
		},
		{
			name:    "blank group ID",
			config:  &QueueConfig{GroupID: "  ", Topics: []string{"orders"}},
			wantErr: "kafka: queue group_id is required",
		},
		{
			name:    "missing topics",
			config:  &QueueConfig{GroupID: "orders-workers"},
			wantErr: "kafka: queue requires at least one topic",
		},
		{
			name:    "blank topic",
			config:  &QueueConfig{GroupID: "orders-workers", Topics: []string{"orders", " "}},
			wantErr: "kafka: queue topic 1 is blank",
		},
		{
			name:    "duplicate topic",
			config:  &QueueConfig{GroupID: "orders-workers", Topics: []string{"orders", "orders"}},
			wantErr: `kafka: queue topic "orders" is duplicated`,
		},
		{
			name: "invalid offset reset",
			config: &QueueConfig{
				GroupID:     "orders-workers",
				Topics:      []string{"orders"},
				OffsetReset: "beginning",
			},
			wantErr: "kafka: queue offset_reset must be earliest or latest",
		},
		{
			name: "negative buffer",
			config: &QueueConfig{
				GroupID:        "orders-workers",
				Topics:         []string{"orders"},
				BufferPerTopic: -1,
			},
			wantErr: "kafka: queue buffer_per_topic must be zero or positive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertKafkaErrorContains(t, tt.config.validateQueueConfig(), tt.wantErr)
		})
	}
}

func TestValidateConfig(t *testing.T) {
	tests := []struct {
		name         string
		config       Config
		wantErr      string
		wantClientID string
	}{
		{
			name:         "defaults client ID",
			config:       Config{Brokers: []string{"broker:9092"}},
			wantClientID: defaultClientID,
		},
		{
			name:         "preserves client ID",
			config:       Config{Brokers: []string{"broker:9092"}, ClientID: "orders"},
			wantClientID: "orders",
		},
		{
			name:    "missing brokers",
			config:  Config{},
			wantErr: "kafka: at least one broker is required",
		},
		{
			name:    "blank broker",
			config:  Config{Brokers: []string{"broker:9092", "  "}},
			wantErr: "kafka: broker 1 is blank",
		},
		{
			name: "certificate without key",
			config: Config{
				Brokers: []string{"broker:9092"},
				TLS:     &TLSConfig{CertFile: "client.pem"},
			},
			wantErr: "kafka: tls cert_file and key_file must be configured together",
		},
		{
			name: "key without certificate",
			config: Config{
				Brokers: []string{"broker:9092"},
				TLS:     &TLSConfig{KeyFile: "client.key"},
			},
			wantErr: "kafka: tls cert_file and key_file must be configured together",
		},
		{
			name: "sasl requires tls",
			config: Config{
				Brokers: []string{"broker:9092"},
				SASL:    &SASLConfig{Mechanism: "PLAIN", Username: "user", Password: "pass"},
			},
			wantErr: "kafka: sasl requires tls",
		},
		{
			name: "sasl username required",
			config: Config{
				Brokers: []string{"broker:9092"},
				TLS:     &TLSConfig{},
				SASL:    &SASLConfig{Mechanism: "PLAIN", Password: "pass"},
			},
			wantErr: "kafka: sasl username is required",
		},
		{
			name: "sasl password required",
			config: Config{
				Brokers: []string{"broker:9092"},
				TLS:     &TLSConfig{},
				SASL:    &SASLConfig{Mechanism: "PLAIN", Username: "user"},
			},
			wantErr: "kafka: sasl password is required",
		},
		{
			name: "unsupported sasl mechanism",
			config: Config{
				Brokers: []string{"broker:9092"},
				TLS:     &TLSConfig{},
				SASL:    &SASLConfig{Mechanism: "MD5", Username: "user", Password: "pass"},
			},
			wantErr: `kafka: unsupported sasl mechanism "MD5"`,
		},
		{
			name: "plain",
			config: Config{
				Brokers: []string{"broker:9092"},
				TLS:     &TLSConfig{},
				SASL:    &SASLConfig{Mechanism: "PLAIN", Username: "user", Password: "pass"},
			},
			wantClientID: defaultClientID,
		},
		{
			name: "scram sha 256",
			config: Config{
				Brokers: []string{"broker:9092"},
				TLS:     &TLSConfig{},
				SASL:    &SASLConfig{Mechanism: "SCRAM-SHA-256", Username: "user", Password: "pass"},
			},
			wantClientID: defaultClientID,
		},
		{
			name: "scram sha 512",
			config: Config{
				Brokers: []string{"broker:9092"},
				TLS:     &TLSConfig{},
				SASL:    &SASLConfig{Mechanism: "SCRAM-SHA-512", Username: "user", Password: "pass"},
			},
			wantClientID: defaultClientID,
		},
	}

	for _, tt := range tests {
		runConfigValidationCase(t, tt)
	}
}

type configValidationCase struct {
	name         string
	config       Config
	wantErr      string
	wantClientID string
}

func runConfigValidationCase(t *testing.T, tt configValidationCase) {
	t.Helper()
	t.Run(tt.name, func(t *testing.T) {
		err := validateConfig(&tt.config)
		assertKafkaErrorContains(t, err, tt.wantErr)
		if tt.wantErr != "" {
			return
		}
		if tt.config.ClientID != tt.wantClientID {
			t.Fatalf("ClientID = %q, want %q", tt.config.ClientID, tt.wantClientID)
		}
	})
}

func assertKafkaErrorContains(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" {
		assertNoKafkaError(t, err)
		return
	}
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want substring %q", err, want)
	}
}
