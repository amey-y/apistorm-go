# ApiStorm

One tool for testing HTTP APIs and SMPP connections, made for developers and testers of SMS applications.
It sends requests, **compares the replies of several hosts or versions**, runs regression and negative tests, creates load,
receives delivery reports, and simulates both the API and the message centre when the real ones are not available.

It is a single program with a web page inside: no database server, no runtime to install.

## Start

**Docker**

```bash
docker compose up -d                       # http://localhost:7070
docker compose logs apistorm               # shows the generated password of the user "admin"
```

To choose the login yourself, copy `.env.example` to `.env` and set `APISTORM_PASSWORD` (at least 8 characters) first.
With `docker compose --profile monitoring up -d` you also get Prometheus and a ready-made Grafana dashboard on http://localhost:3000.

**Without Docker** (Go 1.27 or newer to build; the finished program needs nothing)

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o apistorm .
./apistorm                                 # http://localhost:7070, no login needed on your own computer
```

**First five minutes:** open *Mocks* → **+ Mock SMS API**. This creates a working SMS API and a collection with requests for it.
Open *Send a message* in *Requests* and press **Send**: the reply appears, and shortly after it the delivery report under *Callback*.
For SMPP, use *SMPP* → **Quick setup**. Nothing leaves your computer in either case.

## What it does

| Page | What it is for |
|---|---|
| **Requests** | HTTP, GraphQL, WebSocket, server-sent events and gRPC. Variables, checks, Postman-compatible scripts, OAuth 2.0, JWT, HMAC, AWS signatures. Imports Postman, OpenAPI, HAR and cURL. |
| **Compare & tests** | Sends requests to several hosts and shows the differences. Saved tests with data rows, checks against an OpenAPI description, saved replies, delivery checks, negative tests. |
| **Load test** | Fixed rate, stages or virtual users, over HTTP or SMPP. Speedometers and charts you can arrange, pause, change the speed or reset the statistics while it runs. |
| **Runs** | Results of load tests, compared with each other, exported as HTML, CSV or JSON. |
| **Monitor** | All traffic right now: load, callbacks, mocks, SMPP. |
| **Schedules** | Runs requests, tests and load tests by time or cron expression, and reports to Slack, Teams or any webhook. |
| **Callbacks** | Receives webhooks and delivery reports and matches them to the messages. |
| **Mocks** | Simulated APIs, also made from an OpenAPI file, with errors and delays. |
| **SMPP** | Client for real gateways, and a simulated message centre with adjustable delivery reports. |
| **Numbers** | Creates files with phone numbers and personal data for campaigns, including wrong and duplicate ones on purpose. |

## In a CI pipeline

```bash
# the same request to two hosts; exit code 1 when the replies differ
apistorm compare "curl https://qa.example.com/v1/status" --host qa=https://qa.example.com --host live=https://example.com --ignore '$.time'

# a saved test on the shared server, with a report for the pipeline
apistorm test --suite "Smoke test" --server https://apistorm.example.com --token "$APISTORM_TOKEN" --junit results.xml

# 200 requests per second for a minute; fails when 95 % are not faster than 300 ms
apistorm run --url https://qa.example.com/health --tps 200 --duration 1m --threshold "p95<300" --threshold "errorRate<1"
```

The exit code is 0 when everything passed, 1 when something failed and 2 for a wrong command. `apistorm help` lists all options.

## More

- [Testing guide](docs/testing.md): comparing hosts, regression, negative, delivery and load tests, step by step
- [Running a server](docs/operations.md): settings, users, several instances, monitoring, backup, moving from the Node version

## Please note

- Send load only to systems you own or are allowed to test. In *Settings* you can limit load tests to certain hosts.
- Everyone with the role *editor* can send requests from the server to any address it can reach. Give logins only to people you trust.
- Load tests support HTTP and SMPP, not WebSocket, server-sent events or gRPC.

## Development

```bash
go vet ./... && go test -race ./...
```

The page in `web/` is plain JavaScript without a build step. The code is in `internal/`: `server` (API), `engine` (HTTP and scripts),
`suite`, `diff`, `contract` and `negative` (tests), `load`, `hooks` (callbacks and mocks), `live` (WebSocket, SSE, gRPC), `smpp`, `sms`, `gen` and `files` (numbers), `store` (data), `cli`.
