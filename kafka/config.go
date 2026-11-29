package kafka

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gowok/fp/maps"
	"github.com/gowok/gowok"
)

const defaultClientID = "gowok-kafka"

type Config struct {
	Enabled  bool        `json:"enabled"`
	Brokers  []string    `json:"brokers"`
	ClientID string      `json:"client_id,omitempty"`
	TLS      *TLSConfig  `json:"tls,omitempty"`
	SASL     *SASLConfig `json:"sasl,omitempty"`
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
	if err := validateTLSConfig(config.TLS); err != nil {
		return err
	}
	return validateSASLConfig(config.SASL, config.TLS != nil)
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

func validateTLSConfig(config *TLSConfig) error {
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

func validateSASLConfig(config *SASLConfig, tlsEnabled bool) error {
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
