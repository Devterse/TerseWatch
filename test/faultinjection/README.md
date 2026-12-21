# Fault-injection scenarios (Toxiproxy + k6)

End-to-end proof that TerseWatch detects failures, groups them by
`depends_on`, alerts and announces recovery. Each scenario runs the **real
pipeline in-process**:

real collectors (`mysql`, `redis`, `http`, `change`) → SQLite on a temp dir →
rule engine → incident manager (snapshots, analysis context) →
`notify.Telegram` → fake Telegram Bot API (`internal/testutil`).

Collection runs every 1s with a 2s timeout and `for: 3s` rules, so each fault
fires within seconds. AI is disabled: the API key env var is never set, so
the real "AI disabled" analyzer is used and no network call leaves the host.
Every scenario also runs a healthy `unrelated-api` target with its own down
rule, and asserts that no message ever mentions it and that every message
went to the configured chat.

| Test | Fault | Asserted |
| --- | --- | --- |
| `TestMySQLDownGroupsAppAsImpact` | Toxiproxy `timeout` toxic (packets swallowed) between TerseWatch/app and MySQL; the `app` target (`depends_on: [main-db]`) returns 500 while it cannot reach the DB | one incident `root cause: main-db / impact: app`; after the toxic is removed, exactly one recovery `✅ 복구 #N … impact: app` with its duration |
| `TestMySQLLockContentionUnderLoad` | 3s `latency` toxic on the app's DB path + k6 (`k6/db_lock.js`) sending concurrent orders that lock the same row | `db_lock_waits` (`mysql.innodb_row_lock_current_waits >= 2`) fires on main-db; the incident's stored evidence has `mysql running query … orders` items; drain + remove the toxic → recovery |
| `TestRedisDown` | Toxiproxy proxy disabled (connections closed, new ones refused) | `target_down` incident rooted at `cache` → proxy enabled → recovery |
| `TestRedisMaxmemoryEviction` | `maxmemory 4mb` + `allkeys-lru`, a Go writer filling the cache until keys get evicted | `redis_memory_high` (`redis.memory_usage_percent > 80`) fires; `redis INFO …` evidence is stored; writer stops + `FLUSHALL` → recovery |
| `TestHTTPFiveXXBurstUnderLoad` | k6 (`k6/http_burst.js`) loads `/api`; the test switches the app into a 503 burst and `/health` reports the error rate it sees (> 50% in 2s → 500) | `app_5xx` (`http.status >= 500`) fires → recovers when the burst ends under load; k6 exits 0 and hit failing calls |
| `TestDeployMarkerAppearsInAlert` | a deploy mark (`change.AppendDeployMark`, what `tersewatch deploy-mark` writes) right before the app starts failing | the alert's `최근 변경:` lists `app 배포 v1.4.2 (abc1234)`; recovery follows |

The scenarios share their setup: `harness_test.go` builds and stops the
pipeline and holds the assertions on recorded Telegram messages, and
`containers_test.go` starts the MySQL, Redis, Toxiproxy and k6 containers.
All waits are polls with an upper bound (90s to fire or recover, 3 minutes
for container start including image pull).

## Running

Docker is required (Docker Desktop, colima, or a remote `DOCKER_HOST`).
Everything else (MySQL, Redis, Toxiproxy, k6) runs in containers pulled
automatically.

```bash
# all integration tests of the repo, including these
make test-integration

# only the fault-injection scenarios
go test -race -tags=integration -v ./test/faultinjection/...

# one scenario
go test -race -tags=integration -v -run TestRedisMaxmemoryEviction ./test/faultinjection/...
```

Without the `integration` tag (`go test ./...`, `make test`, CI) the package
compiles and runs nothing.

**Expected duration:** roughly 15–40s per scenario once images are cached
(the two k6 scenarios are the longest: 45–60s of load), about 3–5 minutes for
the whole package. The first run also pulls `mysql:8.4`, `redis:7.4`,
`ghcr.io/shopify/toxiproxy:2.12.0`, `grafana/k6:1.3.0` and testcontainers'
helper images (ryuk, sshd for k6's access to the host).

Images can be overridden, e.g. for a registry mirror: `FI_MYSQL_IMAGE`,
`FI_REDIS_IMAGE`, `FI_TOXIPROXY_IMAGE`, `FI_K6_IMAGE`.

## Notes

- TerseWatch connects with read-only accounts, as in production: MySQL user
  `ro` (PROCESS, REPLICATION CLIENT, SELECT on performance_schema) and a
  Redis ACL user `tersewatch` created from the exact `ACL SETUSER` line of
  `deploy/redis-acl.txt` (the test fails if `ACL LOG` shows a denial). Writes (locking
  orders, filling Redis) come from the test's own admin connections.
- k6 runs in the `grafana/k6` container and reaches the `httptest` app on
  this host through `host.testcontainers.internal` (testcontainers' host port
  forwarding).
- With `-v`, each test logs the alert and recovery texts and the evidence it
  matched. On failure it prints every recorded Telegram message.
