package kafka

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"time"

	kgo "github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"
)

const maxBufferedBytes = 64 << 20

func buildOptions(config Config) ([]kgo.Opt, error) {
	opts, err := connectionOptions(config, kafkaClientID(config))
	if err != nil {
		return nil, err
	}

	opts = append(
		opts,
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProduceRequestTimeout(5*time.Second),
		kgo.RecordDeliveryTimeout(30*time.Second),
		kgo.ProducerLinger(5*time.Millisecond),
		kgo.MaxBufferedBytes(maxBufferedBytes),
	)
	return opts, nil
}

func buildConsumerOptions(config Config, adapter *queueAdapter) ([]kgo.Opt, error) {
	if config.Queue == nil {
		return nil, errors.New("kafka: queue config is required")
	}

	opts, err := connectionOptions(config, kafkaClientID(config)+"-queue")
	if err != nil {
		return nil, err
	}

	resetOffset := kgo.NewOffset().AtStart()
	if config.Queue.OffsetReset == "latest" {
		resetOffset = kgo.NewOffset().AtEnd()
	}
	opts = append(
		opts,
		kgo.ConsumerGroup(config.Queue.GroupID),
		kgo.ConsumeTopics(config.Queue.Topics...),
		kgo.DisableAutoCommit(),
		kgo.ConsumeResetOffset(resetOffset),
		kgo.OnPartitionsAssigned(adapter.onPartitionsAssigned),
		kgo.OnPartitionsRevoked(adapter.onPartitionsRevoked),
		kgo.OnPartitionsLost(adapter.onPartitionsLost),
	)
	return opts, nil
}

func kafkaClientID(config Config) string {
	if config.ClientID != "" {
		return config.ClientID
	}
	return defaultClientID
}

func connectionOptions(config Config, clientID string) ([]kgo.Opt, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(config.Brokers...),
		kgo.ClientID(clientID),
		kgo.DialTimeout(5 * time.Second),
	}
	if config.TLS != nil {
		tlsConfig, err := newTLSConfig(config.TLS)
		if err != nil {
			return nil, err
		}
		opts = append(opts, kgo.DialTLSConfig(tlsConfig))
	}

	mechanism, err := newSASLMechanism(config.SASL)
	if err != nil {
		return nil, err
	}
	if mechanism != nil {
		opts = append(opts, kgo.SASL(mechanism))
	}
	return opts, nil
}

func newTLSConfig(config *TLSConfig) (*tls.Config, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if config.CAFile != "" {
		if err := appendCAFile(tlsConfig, config.CAFile); err != nil {
			return nil, err
		}
	}
	if config.CertFile == "" {
		return tlsConfig, nil
	}

	certificate, err := tls.LoadX509KeyPair(config.CertFile, config.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("kafka: load tls client certificate: %w", err)
	}
	tlsConfig.Certificates = []tls.Certificate{certificate}
	return tlsConfig, nil
}

func appendCAFile(config *tls.Config, path string) error {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("kafka: read tls ca file: %w", err)
	}

	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM(pemBytes) {
		return errors.New("kafka: tls ca file contains no certificates")
	}
	config.RootCAs = roots
	return nil
}

func newSASLMechanism(config *SASLConfig) (sasl.Mechanism, error) {
	if config == nil {
		return nil, nil
	}

	switch config.Mechanism {
	case "PLAIN":
		return plain.Auth{
			User: config.Username,
			Pass: config.Password,
		}.AsMechanism(), nil
	case "SCRAM-SHA-256":
		return scram.Auth{
			User: config.Username,
			Pass: config.Password,
		}.AsSha256Mechanism(), nil
	case "SCRAM-SHA-512":
		return scram.Auth{
			User: config.Username,
			Pass: config.Password,
		}.AsSha512Mechanism(), nil
	default:
		return nil, fmt.Errorf("kafka: unsupported sasl mechanism %q", config.Mechanism)
	}
}
