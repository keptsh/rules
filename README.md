# kept/rules

Self-hosted event detection: feed JSON in, run per-device state machines, fire webhooks on transitions.

**Replaces: AWS IoT Events (retired May 20, 2026)**

Part of [kept](https://github.com/keptsh) — open source that doesn't get shut down.

## How it works

A **detector model** is a small state machine listening to one named **input**. Each state has
ordered transitions, each with a condition over the incoming JSON. When you `POST /inputs/{name}`,
every model listening to that input runs: its detector instance (one per value of the model's `key`
field, e.g. a device id, or a single `default` instance) checks its current state's transitions in
order, takes the first whose condition is true, fires that transition's actions, moves to the next
state and fires the new state's `on_enter` actions. A brand-new detector starts in `initial_state`
and fires its `on_enter` actions first. At most one transition is taken per input.

Actions are webhooks: an HTTP POST of
`{"detector_model","key","event":"transition"|"enter","from","to","input","payload","timestamp","text","content"}`
(`text`/`content` make it readable in Slack or Discord). Models and detector states are saved to
`$KEPT_DATA/rules.json`.

### Conditions

```
temp > 80 && status == "running"
!(armed || door.open) || sensors.0.battery <= 10
```

- Values: numbers, `"strings"` / `'strings'`, `true`, `false`, `null`, and field paths into the input
  (`device.zone.floor`; numeric segments index arrays). Missing fields are `null`.
- Operators, loosest first: `||`, `&&`, `== != < > <= >=`, unary `!`, plus parentheses.
- `<`/`>` compare numbers with numbers and strings with strings; anything else is false.
  A bare value is true unless it is `null`, `false`, `0` or `""`.

## Quick start

```sh
# Docker
docker build -t kept-rules .
docker run -p 8084:8084 -v rules-data:/data kept-rules

# Go (1.22+)
go run .

curl -X POST localhost:8084/detector-models -d '{
  "name": "overheat",
  "input": "telemetry",
  "key": "device.id",
  "initial_state": "normal",
  "states": [
    {"name": "normal", "transitions": [
      {"condition": "temp > 80", "next_state": "alarm",
       "actions": [{"type": "webhook", "url": "https://hooks.slack.com/services/XXX"}]}]},
    {"name": "alarm", "transitions": [{"condition": "temp < 60", "next_state": "normal"}]}
  ]
}'
curl -X POST localhost:8084/inputs/telemetry -d '{"device": {"id": "pump-1"}, "temp": 91}'
curl localhost:8084/detector-models/overheat/detectors
```

## API

| Method | Path | Body | Description |
|---|---|---|---|
| GET | `/healthz` | | `{"ok":true,"service":"rules","version":"0.1.0"}` (never needs a key) |
| GET | `/detector-models` | | List models |
| POST | `/detector-models` | model | Create (409 if it exists); conditions are compiled and checked |
| GET | `/detector-models/{name}` | | Get a model |
| PUT | `/detector-models/{name}` | model | Create or replace; detectors in a removed state restart in `initial_state` |
| DELETE | `/detector-models/{name}` | | Delete the model and its detectors |
| GET | `/detector-models/{name}/detectors` | | Detector instances: key, state, last input |
| DELETE | `/detector-models/{name}/detectors/{key}` | | Reset one detector (it starts fresh on the next input) |
| POST | `/inputs/{name}` | any JSON object | Run every model listening to this input; returns per-detector `from`, `to`, `transitioned`, `actions_fired` (an input no model uses returns empty `results`) |

Model fields: `name`, `description`, `input`, `key` (optional field path), `initial_state` (default:
first state), `states` (`[{name, on_enter: [action], transitions: [{condition, next_state, actions}]}]`).
Action: `{"type": "webhook", "url": "https://...", "payload": <optional JSON passed through>}`.
Names match `[A-Za-z0-9._-]{1,128}`. Errors are `{"error": "message"}` with a 4xx/5xx status.
Webhooks are sent in the background with a 10 s timeout; failures are logged, not retried.

## Configuration

| Variable | Default | Description |
|---|---|---|
| `PORT` | `8084` | Listen port |
| `KEPT_API_KEY` | (unset) | If set, every route except `/healthz` needs `Authorization: Bearer <key>` |
| `KEPT_DATA` | `./data` | Data directory holding `rules.json` (`/data` in the container) |

## Licence

AGPL-3.0-or-later. See [LICENSE](LICENSE).
