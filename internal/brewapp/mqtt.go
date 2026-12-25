package brewapp

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/fako1024/btscale/pkg/felicita"
	"github.com/fako1024/btscale/pkg/scale"
)

func (c Config) MQTTConfig() (felicita.MQTTConfig, error) {
	var cfg felicita.MQTTConfig

	if c.MQTTBroker == "" {
		return cfg, errors.New("-mqttBroker is required for MQTT")
	}

	if c.MQTTWriteTimeout <= 0 {
		return cfg, errors.New("-mqttWriteTimeout must be positive")
	}

	password := os.Getenv("BREW_MQTT_PASSWORD")

	if c.MQTTPasswordFile != "" {
		data, err := os.ReadFile(c.MQTTPasswordFile)
		if err != nil {
			return cfg, fmt.Errorf("read MQTT password file: %w", err)
		}

		password = string(data)
		if p, ok := strings.CutSuffix(password, "\n"); ok {
			password = strings.TrimSuffix(p, "\r")
		}
	}

	// btscale validates URL, credentials, prefix and TLS before starting workers.
	return felicita.MQTTConfig{
		BrokerURL: c.MQTTBroker, TopicPrefix: c.MQTTPrefix, ClientID: c.MQTTClientID,
		Username: c.MQTTUser, Password: password, CAFile: c.MQTTCAFile,
		WriteTimeout: c.MQTTWriteTimeout,
	}, nil
}

func OpenMQTT(opts felicita.MQTTConfig, logger scale.Logger, buzzer felicita.BuzzerSetting) (*felicita.Felicita, func() error, error) {
	if buzzer != "" && buzzer != felicita.BuzzerSettingOn && buzzer != felicita.BuzzerSettingOff {
		return nil, nil, errors.New("-force-scale-buzzer must be ON, OFF or empty")
	}

	s, err := felicita.New(felicita.WithLogger(logger), felicita.WithMQTT(opts), felicita.WithForceBuzzerSettingOnConnect(buzzer))
	if err != nil {
		return nil, nil, err
	}

	return s, sync.OnceValue(s.Close), nil
}
