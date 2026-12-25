# Go package to facilitate tracking of coffee brew processes via remote (e.g. Bluetooth) scales

[![Github Release](https://img.shields.io/github/release/fako1024/brew.svg)](https://github.com/fako1024/brew/releases)
[![GoDoc](https://godoc.org/github.com/fako1024/brew?status.svg)](https://godoc.org/github.com/fako1024/brew/)
[![Go Report Card](https://goreportcard.com/badge/github.com/fako1024/brew)](https://goreportcard.com/report/github.com/fako1024/brew)
[![Build/Test Status](https://github.com/fako1024/brew/workflows/Go/badge.svg)](https://github.com/fako1024/brew/actions?query=workflow%3AGo)

This package allows to extract weight and timing data from Bluetooth-based remote scales, providing automatic detection, tracking and analysis of coffee / espresso brew processes. Data tracking can be configured to the setup at hand and results can be emitted to e.g. an InfluxDB for long-term tracking.

**NOTE: This package is currently work in progress. Interfaces and implementation are subject to change.** 

## Running brew

Build with Go 1.26 or newer: `go build -o ./brew-server ./cmd/brew`. The module
pins btscale `v1.0.5`; no local workspace is required.

**Local Bluetooth (Pi).** Keep the existing service and adapter permissions.
Omitting `-transport` selects `gatt` and uses the existing local scale ID. For example:

```sh
./brew-server -influxEndpoint "$INFLUX_ENDPOINT" \
  -influxUser "$INFLUX_USER" -influxPassword "$INFLUX_PASSWORD"
```

**Home Assistant and MQTT.** Stop the Pi daemon before enabling the Felicita
0.2.0 bridge. In HA select the Echo and scale MAC. Run one brew process on a
server with network access to the broker and InfluxDB. It needs no privileged
container, Bluetooth mount or local adapter. Keep the server and HA clocks
synchronized (command IDs have a ±10 s window). Use one bridge and one command
producer per prefix; two brew consumers can duplicate database writes.

Use a dedicated broker account with only these permissions (Mosquitto ACL example):

```text
user brew
topic read ble/felicita/connected
topic read ble/felicita/notify
topic read ble/felicita/write_result/+
topic write ble/felicita/write/+
```

Only the controller should have write access to `write/+`. Never retain commands.
Match `-mqttPrefix` to the HA entry and ACLs without a trailing slash. Set
`BROKER_URL` to `ssl://host:8883` (optional `-mqttCAFile` for extra PEM roots)
or `tcp://host:1883` for plaintext. Retain the existing database credentials,
`-beansWeightSingle`, `-beansWeightDouble` and `-grindSetting` overrides.

```sh
./brew-server -transport mqtt \
  -mqttBroker "$BROKER_URL" -mqttPrefix ble/felicita \
  -mqttUser "$BROKER_USER" -mqttPasswordFile /run/secrets/brew_mqtt \
  -influxEndpoint "$INFLUX_ENDPOINT" -api 127.0.0.1:8099 \
  -influxUser "$INFLUX_USER" -influxPassword "$INFLUX_PASSWORD"
```

The password file overrides `BREW_MQTT_PASSWORD`; only one final LF or CRLF is
removed. Omit `-mqttClientID` for a generated ID. `-mqttWriteTimeout` defaults
to 5s per command. The API defaults to `:8099`; use `-api ''` to disable it.
`POST /toggle_buzzer` returns 200 on success or 500 on a command error.
Do not retry ambiguous toggles. A failed completion buzz still allows storage.

The service can start with the scale off. A disconnect discards unfinished
shots. Samples use Go receipt time; QoS 0 cannot recover missing samples.

**Rollback:** Stop the server process, disable the HA bridge to release the
scale, then restart the Pi service with `-transport gatt` or its original flags.

## Running brewmeater

`brewmeater` uses MQTT for both the Felicita scale and the MEATER probe.
Home Assistant owns both BLE connections. Configure the probe in BLE to MQTT
0.3.0 and match its prefix with `-mqttMeaterPrefix` (default `ble/meater`).
The host needs no Bluetooth adapter or BLE permissions. Remove `-disableMeater`
from existing launch commands. Local Bluetooth discovery and RSSI metrics
are no longer collected.
Stop any other brew consumer for this scale before starting the combined service.

```sh
go build -o ./brewmeater-server ./cmd/brewmeater
./brewmeater-server \
  -mqttBroker "$BROKER_URL" -mqttPrefix ble/felicita -mqttMeaterPrefix ble/meater \
  -mqttUser "$BROKER_USER" -mqttPasswordFile /run/secrets/brew_mqtt \
  -influxEndpoint "$INFLUX_ENDPOINT" -api 127.0.0.1:8080 \
  -influxUser "$INFLUX_USER" -influxPassword "$INFLUX_PASSWORD"
```

Both subscriptions use the same broker, credentials and CA roots. Leave
`-mqttClientID` empty for independent generated IDs. With an explicit ID, the
scale uses it unchanged and the probe appends `-meater`. Add these read-only
permissions to the scale account's ACLs above:

```text
topic read ble/meater/connected
topic read ble/meater/temperature
topic read ble/meater/battery
topic read ble/meater/info/manufacturer
topic read ble/meater/info/model
topic read ble/meater/info/firmware
topic read ble/meater/info/software
```

The service checks the latest live probe sample every 3 seconds. Samples expire
after 15 seconds. Changed temperatures are written to `meater.temp` with the
original MQTT receipt time. The `dev` tag uses the probe model, falling back
to the probe prefix until model metadata arrives. The InfluxDB account needs
write access to both `brews` and `meater`. Either device can be offline while
the other continues working.
`GET /metrics` and `POST /toggle_buzzer` share `-api` (default `:8080`).
Set `-api ''` to disable both. Keep `-force-scale-buzzer` unset to preserve
the current setting, or specify `ON` or `OFF` to enforce it on connection.
For local scale rollback, stop `brewmeater`, disable the HA bridge and restart
the previous local service.

**Integration check:** `go test -tags integration ./cmd/brew ./cmd/brewmeater`
uses loopback MQTT brokers and fake InfluxDB endpoints. Both shot classes run
in parallel with real-time ramps of about 11 seconds.
