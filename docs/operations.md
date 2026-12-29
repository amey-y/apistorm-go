# Running a server

## Settings

Every setting is an environment variable (Docker: in the file `.env`, see `.env.example`) or an option of the program.

| Variable | Option | Default | |
|---|---|---|---|
| `APISTORM_PORT` / `APISTORM_HOST` | `--port` / `--host` | 7070 / 127.0.0.1 | page and API |
| `APISTORM_CB_PORT` / `APISTORM_CB_HOST` | `--cb-port` / `--cb-host` | 7071 / 127.0.0.1 | callbacks |
| `APISTORM_DATA` | `--data-dir` | `~/.apistorm/<instance>` | where the data is kept |
| `APISTORM_USER`, `APISTORM_PASSWORD` | `--user`, `--password` | `admin` / none | creates or updates this administrator at every start; the password needs at least 8 characters |
| `APISTORM_INSTANCE`, `APISTORM_COLOR` | `--instance`, `--color` | | name and colour in the page |
| `APISTORM_SECRET_KEY` | | a key file in the data folder | encrypts the stored data |
| `APISTORM_PUBLIC_URL` | | | address behind a reverse proxy |
| `APISTORM_SCRIPTS` | | `on` | `off` stops all request scripts |
| `APISTORM_METRICS_TOKEN_FILE` | | | see [Monitoring](#monitoring) |
| `TZ` | | system | time zone of the schedules |

In Docker, `APISTORM_PORT` and `APISTORM_CB_PORT` in `.env` are the ports on your computer. Inside the container they are always 7070 and 7071.

Ports that the compose file publishes: 7070 page, 7071 callbacks, 7100-7110 mock servers and more callback ports, 2775 simulated message centre.
In Docker, choose mock ports from this range, otherwise nobody can reach them.

## Users

On your own computer no login is needed. As soon as other computers can reach the server (`--host 0.0.0.0`, and always in Docker), it is.
Without `APISTORM_PASSWORD` a user `admin` is created and its password is written to the log once.

Roles: **viewer** looks at everything, with secrets hidden; **editor** sends and changes requests; **admin** also manages users, settings and cleanup.
For pipelines, every user can create API tokens: menu **⚙** → *Account*. Forgotten password: stop the server, then run `apistorm passwd NAME`.

The server speaks plain HTTP. For access over a network that you do not trust, put a reverse proxy with TLS in front of it and set `APISTORM_PUBLIC_URL`.
The proxy must not buffer replies, or the page gets no live updates. For nginx:

```nginx
location / {
    proxy_pass http://127.0.0.1:7070;
    proxy_set_header Host $host;
    proxy_buffering off;
    proxy_read_timeout 1h;
    client_max_body_size 64m;
}
```

## Callback address

Your application must be able to send its reports to ApiStorm. Enter the address under which it can reach port 7071 in *Settings* →
*Public callback base URL*, for example `http://apistorm.internal:7071`. Callbacks need no login, because the sender could not log in.
From inside the container, programs on the same computer are reachable as `http://host.docker.internal:<port>`.

## Several instances

One instance is enough to test many hosts and versions of your application: add them as [targets](testing.md#compare-several-hosts-or-versions).
Use separate instances when teams need separate data and users.

- **Docker:** `docker-compose.instances.yml` contains an example with a second instance on port 7170:
  `docker compose -f docker-compose.yml -f docker-compose.instances.yml up -d`
- **Without Docker:** `apistorm --instance v2 --port 7170 --cb-port 7171 --color seagreen`. Its data is in `~/.apistorm/v2`.

## Monitoring

`docker compose --profile monitoring up -d` starts Prometheus and Grafana. The dashboard *ApiStorm* is on http://localhost:3000 (user `admin`, password `admin`, unless
`GRAFANA_PASSWORD` was set before the first start). It shows throughput with speedometers, results, load tests, response times,
delivery reports, the last result of every test per target, and SMPP binds.

- Grafana only answers on this computer. To open it to others, set `GRAFANA_PASSWORD` and then `GRAFANA_BIND=0.0.0.0`.
- To change the dashboard, use *Save as* in Grafana. The original always comes from `monitoring/grafana/dashboards/apistorm.json`.
- Add more instances to `monitoring/targets.yml`.
- Prometheus keeps 30 days (`PROMETHEUS_KEEP`).

**With your own Prometheus:** read `/metrics` with a user's API token, or set `APISTORM_METRICS_TOKEN_FILE`. ApiStorm creates this file with a random token
that opens `/metrics` and nothing else. All names start with `apistorm_`.

## Cleanup

Menu **⚙** → *Storage and cleanup…* shows how much space history, results, callbacks and generated files take. Old entries are deleted automatically after the number of days set there,
and you can clean up by hand at any time. Entries marked **Keep** are never deleted.

## Backup

The data is one folder. Stop the server and copy it:

```bash
docker compose stop apistorm
docker run --rm -v apistorm-go_data:/data -v "$PWD:/backup" alpine tar czf /backup/apistorm-data.tgz -C /data .
docker compose start apistorm
```

`docker volume ls` shows the name of the volume if yours differs. If you set `APISTORM_SECRET_KEY`, keep it as well: without it the backup cannot be read.
*Export* → workspace saves collections, environments, tests, connections and presets as one readable file. **This file contains the passwords in plain text.**

## Moving from the Node version

Stop the old version, then copy its data into an empty data folder:

```bash
apistorm migrate --from /path/to/old/data
```

Ports, options and environment variables have the same names. What is different:

- The default data folder is `~/.apistorm/default`, not `./data`.
- Without a login the server only accepts connections from its own computer.
- Scripts run in an isolated engine without access to files or programs of the server.
