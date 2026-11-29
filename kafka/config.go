package kafka

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/gowok/fp/maps"
	"github.com/gowok/gowok"
	kgo "github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"
)

const (
	defaultClientID  = "gowok-kafka"
	maxBufferedBytes = 64 << 20
)

type Config struct {
	Enabled  bool         `json:"enabled"`
	Brokers  []string     `json:"brokers"`
	ClientID string       `json:"client_id,omitempty"`
	TLS      *TLSConfig   `json:"tls,omitempty"`
	SASL     *SASLConfig  `json:"sasl,omitempty"`
	Queue    *QueueConfig `json:"queue,omitempty"`
}

type QueueConfig struct {
	GroupID        string   `json:"group_id"`
	Topics         []string `json:"topics"`
	OffsetReset    string   `json:"offset_reset,omitempty"`
	BufferPerTopic int      `json:"buffer_per_topic,omitempty"`
}

type TLSConfig struct {
	CAFile   string `json:"ca_file,omitempty"`
	CertFile string `json:"cert_file,omitempty"`
	KeyFile  string `json:"key_file,omitempty"`
}

type SASLConfig struct {
	Mechanism string `json:"mechanism"`
	Username  string `json:"username"`
	Password  string `json:"password"`
}

func decodeConfig() (Config, error) {
	configMap := maps.Get(gowok.Config.Map(), plugin, map[string]any{})
	config := Config{}
	if err := maps.ToStruct(configMap, &config); err != nil {
		return Config{}, fmt.Errorf("kafka: decode config: %w", err)
	}
	return config, nil
}

func validateConfig(config *Config) error {
	if err := validateBrokers(config.Brokers); err != nil {
		return err
	}
	if config.ClientID == "" {
		config.ClientID = defaultClientID
	}
	if err := config.TLS.validateTLSConfig(); err != nil {
		return err
	}
	if err := config.SASL.validateSASLConfig(config.TLS != nil); err != nil {
		return err
	}
	return config.Queue.validateQueueConfig()
}

func (config *QueueConfig) validateQueueConfig() error {
	if config == nil {
		return nil
	}
	if strings.TrimSpace(config.GroupID) == "" {
		return errors.New("kafka: queue group_id is required")
	}
	if len(config.Topics) == 0 {
		return errors.New("kafka: queue requires at least one topic")
	}

	seen := make(map[string]struct{}, len(config.Topics))
	for index, topic := range config.Topics {
		if strings.TrimSpace(topic) == "" {
			return fmt.Errorf("kafka: queue topic %d is blank", index)
		}
		if _, ok := seen[topic]; ok {
			return fmt.Errorf("kafka: queue topic %q is duplicated", topic)
		}
		seen[topic] = struct{}{}
	}

	switch config.OffsetReset {
	case "", "earliest", "latest":
	default:
		return errors.New("kafka: queue offset_reset must be earliest or latest")
	}
	if config.BufferPerTopic < 0 {
		return errors.New("kafka: queue buffer_per_topic must be zero or positive")
	}
	return nil
}

func validateBrokers(brokers []string) error {
	if len(brokers) == 0 {
		return errors.New("kafka: at least one broker is required")
	}
	for index, broker := range brokers {
		if strings.TrimSpace(broker) == "" {
			return fmt.Errorf("kafka: broker %d is blank", index)
		}
	}
	return nil
}

func (config *TLSConfig) validateTLSConfig() error {
	if config == nil {
		return nil
	}
	hasCert := config.CertFile != ""
	hasKey := config.KeyFile != ""
	if hasCert != hasKey {
		return errors.New("kafka: tls cert_file and key_file must be configured together")
	}
	return nil
}

func (config *SASLConfig) validateSASLConfig(tlsEnabled bool) error {
	if config == nil {
		return nil
	}
	if !tlsEnabled {
		return errors.New("kafka: sasl requires tls")
	}
	if config.Username == "" {
		return errors.New("kafka: sasl username is required")
	}
	if config.Password == "" {
		return errors.New("kafka: sasl password is required")
	}
	switch config.Mechanism {
	case "PLAIN", "SCRAM-SHA-256", "SCRAM-SHA-512":
		return nil
	default:
		return fmt.Errorf("kafka: unsupported sasl mechanism %q", config.Mechanism)
	}
}

func (config Config) buildOptions() ([]kgo.Opt, error) {
	opts, err := config.connectionOptions(config.kafkaClientID())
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

func (config Config) buildConsumerOptions(adapter *queueAdapter) ([]kgo.Opt, error) {
	if config.Queue == nil {
		return nil, errors.New("kafka: queue config is required")
	}

	opts, err := config.connectionOptions(config.kafkaClientID() + "-queue")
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

func (config Config) kafkaClientID() string {
	if config.ClientID != "" {
		return config.ClientID
	}
	return defaultClientID
}

func (config Config) connectionOptions(clientID string) ([]kgo.Opt, error) {
	opts := []kgo.Opt{
		kgo.SeedBrokers(config.Brokers...),
		kgo.ClientID(clientID),
		kgo.DialTimeout(5 * time.Second),
	}
	if config.TLS != nil {
		tlsConfig, err := config.TLS.newTLSConfig()
		if err != nil {
			return nil, err
		}
		opts = append(opts, kgo.DialTLSConfig(tlsConfig))
	}

	mechanism, err := config.SASL.newSASLMechanism()
	if err != nil {
		return nil, err
	}
	if mechanism != nil {
		opts = append(opts, kgo.SASL(mechanism))
	}
	return opts, nil
}

func (config *TLSConfig) newTLSConfig() (*tls.Config, error) {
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

func (config *SASLConfig) newSASLMechanism() (sasl.Mechanism, error) {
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
