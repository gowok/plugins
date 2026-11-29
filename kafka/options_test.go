package kafka

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	kgo "github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
)

func TestBuildOptions(t *testing.T) {
	cluster := newKfakeCluster(t)
	brokers := cluster.ListenAddrs()
	client := newOptionsClient(t, Config{Brokers: brokers})

	tests := []struct {
		name   string
		option any
		want   any
	}{
		{name: "seed brokers", option: kgo.SeedBrokers, want: brokers},
		{name: "default client ID", option: kgo.ClientID, want: defaultClientID},
		{name: "all ISR acks", option: kgo.RequiredAcks, want: kgo.AllISRAcks()},
		{name: "dial timeout", option: kgo.DialTimeout, want: 5 * time.Second},
		{name: "produce request timeout", option: kgo.ProduceRequestTimeout, want: 5 * time.Second},
		{name: "delivery timeout", option: kgo.RecordDeliveryTimeout, want: 30 * time.Second},
		{name: "linger", option: kgo.ProducerLinger, want: 5 * time.Millisecond},
		{name: "buffer limit", option: kgo.MaxBufferedBytes, want: int64(maxBufferedBytes)},
		{name: "auto topic creation disabled", option: kgo.AllowAutoTopicCreation, want: false},
		{name: "idempotence enabled", option: kgo.DisableIdempotentWrite, want: false},
	}

	for _, tt := range tests {
		runOptionCase(t, client, tt)
	}
}

func TestBuildConsumerOptions(t *testing.T) {
	cluster := newKfakeCluster(t, testTopic, "gowok-queue-payments")
	adapter, err := newQueueAdapter(QueueConfig{
		GroupID: "orders-workers",
		Topics:  []string{testTopic, "gowok-queue-payments"},
	}, nil)
	assertNoKafkaError(t, err)
	client := newConsumerOptionsClient(t, Config{
		Brokers:  cluster.ListenAddrs(),
		ClientID: "orders",
		Queue: &QueueConfig{
			GroupID: "orders-workers",
			Topics:  []string{testTopic, "gowok-queue-payments"},
		},
	}, adapter)

	tests := []optionCase{
		{name: "seed brokers", option: kgo.SeedBrokers, want: cluster.ListenAddrs()},
		{name: "consumer client ID", option: kgo.ClientID, want: "orders-queue"},
		{name: "consumer group", option: kgo.ConsumerGroup, want: "orders-workers"},
		{
			name:   "consumer topics",
			option: kgo.ConsumeTopics,
			want:   []string{testTopic, "gowok-queue-payments"},
		},
		{name: "manual commits", option: kgo.DisableAutoCommit, want: true},
	}
	for _, tt := range tests {
		runOptionCase(t, client, tt)
	}

	callbacks := []any{
		kgo.OnPartitionsAssigned,
		kgo.OnPartitionsRevoked,
		kgo.OnPartitionsLost,
	}
	for _, option := range callbacks {
		if client.OptValue(option) == nil {
			t.Fatalf("OptValue(%T) = nil, want rebalance callback", option)
		}
	}
}

func TestBuildConsumerOptionsOffsetReset(t *testing.T) {
	tests := []struct {
		name  string
		reset string
		want  kgo.Offset
	}{
		{name: "default earliest", want: kgo.NewOffset().AtStart()},
		{name: "explicit earliest", reset: "earliest", want: kgo.NewOffset().AtStart()},
		{name: "latest", reset: "latest", want: kgo.NewOffset().AtEnd()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newKfakeCluster(t, testTopic)
			adapter, err := newQueueAdapter(QueueConfig{
				GroupID:     "orders-workers",
				Topics:      []string{testTopic},
				OffsetReset: tt.reset,
			}, nil)
			assertNoKafkaError(t, err)
			client := newConsumerOptionsClient(t, Config{
				Brokers: cluster.ListenAddrs(),
				Queue: &QueueConfig{
					GroupID:     "orders-workers",
					Topics:      []string{testTopic},
					OffsetReset: tt.reset,
				},
			}, adapter)

			got := client.OptValue(kgo.ConsumeResetOffset)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ConsumeResetOffset = %#v, want %#v", got, tt.want)
			}
			if gotID := client.OptValue(kgo.ClientID); gotID != defaultClientID+"-queue" {
				t.Fatalf("ClientID = %#v, want %q", gotID, defaultClientID+"-queue")
			}
		})
	}
}

func TestBuildConsumerOptionsRequiresQueue(t *testing.T) {
	_, err := Config{Brokers: []string{"broker:9092"}}.buildConsumerOptions(nil)
	assertKafkaErrorContains(t, err, "kafka: queue config is required")
}

type optionCase struct {
	name   string
	option any
	want   any
}

func runOptionCase(t *testing.T, client *kgo.Client, tt optionCase) {
	t.Helper()
	t.Run(tt.name, func(t *testing.T) {
		got := client.OptValue(tt.option)
		if !reflect.DeepEqual(got, tt.want) {
			t.Fatalf("OptValue(%T) = %#v, want %#v", tt.option, got, tt.want)
		}
	})
}

func TestBuildOptionsWithTLSAndSASL(t *testing.T) {
	cluster := newKfakeCluster(t)
	client := newOptionsClient(t, Config{
		Brokers:  cluster.ListenAddrs(),
		ClientID: "secure-producer",
		TLS:      &TLSConfig{},
		SASL: &SASLConfig{
			Mechanism: "PLAIN",
			Username:  "user",
			Password:  "pass",
		},
	})

	if got := client.OptValue(kgo.ClientID); got != "secure-producer" {
		t.Fatalf("ClientID = %#v, want secure-producer", got)
	}
	tlsConfig, ok := client.OptValue(kgo.DialTLSConfig).(*tls.Config)
	if !ok || tlsConfig == nil {
		t.Fatalf("DialTLSConfig = %#v, want *tls.Config", client.OptValue(kgo.DialTLSConfig))
	}
	if tlsConfig.MinVersion != tls.VersionTLS12 || tlsConfig.InsecureSkipVerify {
		t.Fatalf("TLS config = %#v, want TLS 1.2 minimum with verification", tlsConfig)
	}
	mechanisms, ok := client.OptValue(kgo.SASL).([]sasl.Mechanism)
	if !ok || len(mechanisms) != 1 || mechanisms[0].Name() != "PLAIN" {
		t.Fatalf("SASL = %#v, want one PLAIN mechanism", client.OptValue(kgo.SASL))
	}
}

func TestNewTLSConfig(t *testing.T) {
	caFile, certFile, keyFile := writeTestCertificate(t)
	tests := []struct {
		name      string
		config    TLSConfig
		wantRoots bool
		wantCerts int
	}{
		{name: "system roots", config: TLSConfig{}},
		{name: "custom CA", config: TLSConfig{CAFile: caFile}, wantRoots: true},
		{
			name: "client certificate",
			config: TLSConfig{
				CAFile:   caFile,
				CertFile: certFile,
				KeyFile:  keyFile,
			},
			wantRoots: true,
			wantCerts: 1,
		},
	}

	for _, tt := range tests {
		runTLSConfigCase(t, tt)
	}
}

type tlsConfigCase struct {
	name      string
	config    TLSConfig
	wantRoots bool
	wantCerts int
}

func runTLSConfigCase(t *testing.T, tt tlsConfigCase) {
	t.Helper()
	t.Run(tt.name, func(t *testing.T) {
		got, err := tt.config.newTLSConfig()
		assertNoKafkaError(t, err)
		if got.MinVersion != tls.VersionTLS12 || got.InsecureSkipVerify {
			t.Fatalf("TLS config = %#v, want TLS 1.2 minimum with verification", got)
		}
		if (got.RootCAs != nil) != tt.wantRoots {
			t.Fatalf("RootCAs present = %t, want %t", got.RootCAs != nil, tt.wantRoots)
		}
		if len(got.Certificates) != tt.wantCerts {
			t.Fatalf("certificates = %d, want %d", len(got.Certificates), tt.wantCerts)
		}
	})
}

func TestNewTLSConfigErrors(t *testing.T) {
	directory := t.TempDir()
	invalidCA := filepath.Join(directory, "invalid-ca.pem")
	writeTestFile(t, invalidCA, []byte("not a certificate"))
	_, certFile, _ := writeTestCertificate(t)

	tests := []struct {
		name    string
		config  TLSConfig
		wantErr string
	}{
		{
			name:    "missing CA",
			config:  TLSConfig{CAFile: filepath.Join(directory, "missing.pem")},
			wantErr: "kafka: read tls ca file",
		},
		{
			name:    "invalid CA",
			config:  TLSConfig{CAFile: invalidCA},
			wantErr: "kafka: tls ca file contains no certificates",
		},
		{
			name:    "missing client key",
			config:  TLSConfig{CertFile: certFile, KeyFile: filepath.Join(directory, "missing.key")},
			wantErr: "kafka: load tls client certificate",
		},
	}

	for _, tt := range tests {
		runTLSConfigErrorCase(t, tt)
	}
}

type tlsConfigErrorCase struct {
	name    string
	config  TLSConfig
	wantErr string
}

func runTLSConfigErrorCase(t *testing.T, tt tlsConfigErrorCase) {
	t.Helper()
	t.Run(tt.name, func(t *testing.T) {
		_, err := tt.config.newTLSConfig()
		assertKafkaErrorContains(t, err, tt.wantErr)
	})
}

func TestNewSASLMechanism(t *testing.T) {
	tests := []struct {
		mechanism string
		wantName  string
		wantBytes []byte
		contains  []byte
	}{
		{
			mechanism: "PLAIN",
			wantName:  "PLAIN",
			wantBytes: []byte("\x00user\x00pass"),
		},
		{
			mechanism: "SCRAM-SHA-256",
			wantName:  "SCRAM-SHA-256",
			contains:  []byte("n=user,r="),
		},
		{
			mechanism: "SCRAM-SHA-512",
			wantName:  "SCRAM-SHA-512",
			contains:  []byte("n=user,r="),
		},
	}

	for _, tt := range tests {
		runSASLMechanismCase(t, tt)
	}
}

type saslMechanismCase struct {
	mechanism string
	wantName  string
	wantBytes []byte
	contains  []byte
}

func runSASLMechanismCase(t *testing.T, tt saslMechanismCase) {
	t.Helper()
	t.Run(tt.mechanism, func(t *testing.T) {
		saslConfig := SASLConfig{
			Mechanism: tt.mechanism,
			Username:  "user",
			Password:  "pass",
		}
		mechanism, err := saslConfig.newSASLMechanism()
		assertNoKafkaError(t, err)
		if mechanism.Name() != tt.wantName {
			t.Fatalf("mechanism name = %q, want %q", mechanism.Name(), tt.wantName)
		}
		session, initial, err := mechanism.Authenticate(context.Background(), "localhost:9092")
		assertNoKafkaError(t, err)
		if session == nil || len(initial) == 0 {
			t.Fatalf("Authenticate() session = %v, initial = %q", session, initial)
		}
		if tt.wantBytes != nil && !bytes.Equal(initial, tt.wantBytes) {
			t.Fatalf("initial message = %q, want %q", initial, tt.wantBytes)
		}
		if tt.contains != nil && !bytes.Contains(initial, tt.contains) {
			t.Fatalf("initial message = %q, want substring %q", initial, tt.contains)
		}
	})
}

func TestNewSASLMechanismNil(t *testing.T) {
	var config *SASLConfig
	mechanism, err := config.newSASLMechanism()
	assertNoKafkaError(t, err)
	if mechanism != nil {
		t.Fatalf("newSASLMechanism(nil) = %v, want nil", mechanism)
	}
}

func TestNewSASLMechanismUnsupported(t *testing.T) {
	config := SASLConfig{Mechanism: "MD5"}
	_, err := config.newSASLMechanism()
	assertKafkaErrorContains(t, err, `kafka: unsupported sasl mechanism "MD5"`)
}

func newOptionsClient(t *testing.T, config Config) *kgo.Client {
	t.Helper()
	opts, err := config.buildOptions()
	assertNoKafkaError(t, err)
	client, err := kgo.NewClient(opts...)
	assertNoKafkaError(t, err)
	t.Cleanup(client.Close)
	return client
}

func newConsumerOptionsClient(
	t *testing.T,
	config Config,
	adapter *queueAdapter,
) *kgo.Client {
	t.Helper()
	opts, err := config.buildConsumerOptions(adapter)
	assertNoKafkaError(t, err)
	client, err := kgo.NewClient(opts...)
	assertNoKafkaError(t, err)
	t.Cleanup(client.Close)
	return client
}

func writeTestCertificate(t *testing.T) (string, string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	assertNoKafkaError(t, err)

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	certificateDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	assertNoKafkaError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	assertNoKafkaError(t, err)

	directory := t.TempDir()
	caFile := filepath.Join(directory, "ca.pem")
	certFile := filepath.Join(directory, "client.pem")
	keyFile := filepath.Join(directory, "client.key")
	writeTestFile(t, caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificateDER}))
	writeTestFile(t, certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificateDER}))
	writeTestFile(t, keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	return caFile, certFile, keyFile
}

func writeTestFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
