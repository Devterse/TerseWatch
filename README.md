# TerseWatch

TerseWatch는 감시 대상 서비스와 같은 서버에서 도는 **Go 단일 바이너리** 모니터링 도구입니다. YAML에 선언한 대상(host, HTTP/Spring Actuator, MySQL/MariaDB, Redis, Docker, 로그 파일)만 읽기 전용·저부하로 수집하고, 장애를 판정하면 **Telegram**으로 바로 알립니다. 웹 대시보드는 없습니다. 알림·후속 질의·아침 헬스 리포트가 모두 Telegram 대화방에서 이뤄집니다.

- `depends_on`으로 연쇄 장애를 하나로 묶습니다: `root cause: main-db / impact: terselog`.
- 1차 알림은 AI 없이 규칙 기반으로 나가며, **최근 변경**(배포·이미지 변경·재시작·설정 파일 변경), **평소 값 대비 수치**, **유사 과거 인시던트와 해결 메모**를 함께 보여 줍니다.
- **AI 분석은 선택입니다.** `ANTHROPIC_API_KEY`를 넣으면 수십 초 뒤 같은 메시지에 Claude의 원인 분석(원인 / 확신도 / 근거 / 응급조치 / 근본 수정)이 덧붙습니다. 키가 없으면 AI 기능 전체가 꺼지고 규칙 기반 알림만으로 동작합니다. AI는 저장된 증거만 인용하며 애플리케이션 소스 코드는 읽지 않습니다.

## 빠른 시작

```bash
make build VERSION=v1.0.0                   # 또는: CGO_ENABLED=0 go build -trimpath -ldflags='-s -w -X main.version=v1.0.0' -o bin/tersewatch ./cmd/tersewatch
cp config.example.yaml config.yaml          # 대상·룰·chat ID 수정
export TERSEWATCH_TELEGRAM_TOKEN=...        # 필수
export ANTHROPIC_API_KEY=...                # 선택 (없으면 AI 비활성화)
bin/tersewatch check-config -config config.yaml   # 설정 + 필요한 환경 변수 확인 (네트워크 없음)
bin/tersewatch check -config config.yaml -send-test   # 실제 연결 점검 + 각 chat에 테스트 메시지
bin/tersewatch run -config config.yaml      # 로그는 stderr에 JSON (-log-level debug|info|warn|error)
```

`check`가 `0 FAIL`로 끝나면 대상 접속·권한, 룰의 메트릭 이름, Telegram 전송, AI 키·모델이 모두 실제로 동작하는 것입니다([연결 점검](#연결-점검-check)). 설치 후에는 서비스와 같은 계정·환경 파일로 점검하면 파일 읽기 권한 문제까지 드러납니다:

```bash
sudo systemd-run --pipe --wait -p User=tersewatch -p EnvironmentFile=/etc/tersewatch/tersewatch.env \
  /usr/local/bin/tersewatch check -config /etc/tersewatch/config.yaml -send-test
```

운영 서버에는 systemd로 설치합니다([systemd 설치](#systemd-설치)).

## 빌드

Go 툴체인만 있으면 됩니다(CGO 불필요, 순수 Go SQLite).

```bash
go build -trimpath -ldflags='-s -w' -o bin/tersewatch ./cmd/tersewatch
```

`Makefile` 타깃: `make fmt`, `make vet`, `make lint`, `make test`, `make test-integration`, `make ai-eval`, `make build`, `make ci`(`make help`로 목록 확인). 리눅스 서버용 교차 빌드는 `GOOS=linux GOARCH=amd64 make build`. `make build VERSION=v1.4.2`는 버전을 바이너리에 새깁니다(`-X main.version=…`, 기본 `dev`). 버전은 `tersewatch -version`과 시작 로그(`tersewatch started`의 `version`)에 나옵니다.

명령:

| 명령 | 설명 |
| --- | --- |
| `tersewatch [run] -config config.yaml` | 데몬 실행 |
| `tersewatch check-config -config config.yaml` | 설정 검증 + 실행 준비 점검만 하고 종료(네트워크 없음). 빈 `telegram.chat_ids`, 설정이 이름을 적었지만 비어 있는 환경 변수(봇 토큰, `mysql.dsn_env`, `redis.password_env`/`username_env`)를 **한 번에 모두** `FAIL …` 줄로 출력하고 실패 종료. `heartbeat.url_env`가 비어 있으면 `WARN`만. 문제가 없으면 `config OK: N targets, M rules` |
| `tersewatch check -config config.yaml [-send-test] [-timeout 60s]` | 데몬 없이 모든 외부 연결을 한 번씩 실제로 점검([연결 점검](#연결-점검-check)). `FAIL`이 하나라도 있으면 종료 코드 1 |
| `tersewatch deploy-mark -config … -target … -version … -commit …` | 배포 마커 기록 ([배포 마커](#배포-마커-deploy-mark)) |
| `tersewatch -version` (`version`) | 빌드에 새긴 버전 출력 |

`run`도 시작 전에 `check-config`와 같은 준비 점검을 하고, 문제가 있으면 전부 나열한 뒤 시작하지 않습니다.

### 연결 점검 (`check`)

현장 첫 설치나 설정 변경 뒤, 실제 장애가 나기 전에 경로 전체를 확인합니다. 모든 줄은 `OK` / `WARN` / `FAIL`과 이유입니다. 전체 시간은 `-timeout`(기본 60s)으로 제한되며, 대상 수집에는 남은 시간의 절반까지만 씁니다.

| 항목 | 하는 일 |
| --- | --- |
| 설정 | `check-config`의 준비 점검과 같음 |
| 대상(각각) | 데몬과 같은 읽기 전용 수집기를 모든 주기(liveness·metrics·heavy·stream)에 대해 2초 간격으로 두 번 실행(비율·증감 메트릭이 보이도록)하고, Snapshotter(락·실행 중 쿼리·`INFO` 등)를 한 번 실행. 메트릭 개수 출력. 권한 부족(PROCESS 권한, Redis ACL `NOPERM`), 소켓 프록시 거부, 읽을 수 없는 로그 파일 등은 `FAIL` |
| 룰 | 룰의 `metric`이 그 대상에서 실제로 관측되지 않으면 `WARN`(오타, 다른 타입의 메트릭, 꺼진 기능). `target: "*"`이면 어느 대상에서도 관측되지 않을 때. `target_map`으로 옮긴 `docker.*` 메트릭은 옮겨 간 대상의 것으로 보고, docker 대상이 `FAIL`이면 `docker.*` 룰은 판단하지 않음. 에러가 있을 때만 나오는 메트릭(예: 로그가 없을 때)도 여기 걸릴 수 있음 |
| Telegram | `getMe`로 토큰 확인(봇 사용자 이름 출력). privacy mode가 켜져 있으면 `WARN`(그룹에서 `#42 더 자세히` 같은 일반 메시지를 못 봄). `-send-test`면 `chat_ids`마다 `✅ TerseWatch 연결 테스트` 메시지를 보내고 chat별 결과 출력(403: 봇이 강퇴·차단됨, 400: 잘못된 chat ID·슈퍼그룹 전환) |
| AI | 키가 있으면 모델 정보를 한 번 조회(`GET /v1/models/{model}`, 토큰 과금 없음, 인시던트 데이터 전송 없음). 401(키 거부)·403(권한)·404(모델 이름) → `FAIL`과 해결 힌트. 키가 없으면 `OK ai: disabled` |
| 저장소 | `data_dir/tersewatch.db`를 읽기 전용으로 열어 스키마 버전 확인. **만들거나 마이그레이션하지 않음**: 없으면 "run will create it", 오래됐으면 "run will migrate it to vN" |

비밀 값(토큰·키·DSN)은 출력하지 않습니다. 수집기는 데몬과 동일한 읽기 전용 경로만 쓰며 아무것도 저장하지 않습니다.

## 설정

[`config.example.yaml`](config.example.yaml)을 기준으로 설명합니다. 알 수 없는 키는 오류로 거부되며, **비밀 값은 YAML에 쓰지 않고 환경 변수 이름만 적습니다**(`*_env`).

### 전역

| 키 | 기본값 | 설명 |
| --- | --- | --- |
| `data_dir` | `./data` | SQLite(`tersewatch.db`) 위치. 없으면 0750으로 생성 |
| `intervals.liveness` / `metrics` / `heavy` | `10s` / `15s` / `5m` | 생존 확인 / 메트릭 / 무거운 조회(슬로우 쿼리, 장기 트랜잭션, Redis 키 샘플링) 주기 |
| `intervals.stream` | `2s` | 로그·배포 마커 tail 주기 |
| `intervals.timeout` | `5s` | 대상별 수집 타임아웃 |

### 대상(`targets`)

선언한 대상만 수집기가 뜹니다. 이름 `change`는 예약어입니다.

| `type` | 주요 키 | 수집 내용 |
| --- | --- | --- |
| `host` | `disk_paths`(기본 `["/"]`) | CPU, 메모리, 디스크, 네트워크, load. 재부팅을 변경 이벤트로 기록 |
| `http` | `url`, `actuator_base`(선택), `expect_status`(기본 200), `insecure_skip_tls` | 상태 코드·지연. Actuator가 있으면 `/health`와 `/metrics/*`(HikariCP, JVM, `http.server.requests`, `process.uptime`) |
| `mysql` | `dsn_env`, `max_conns`(1~2, 기본 2) | `SHOW GLOBAL STATUS/VARIABLES`, 실행 중 쿼리, InnoDB 트랜잭션·락 대기. `Uptime` 리셋을 재시작 이벤트로 기록 |
| `redis` | `addr`, `username_env`, `password_env`, `db`, `max_conns`(1~2), `scan_sample`(1~1000, 기본 100) | `INFO`, `SLOWLOG`, `SCAN`+`PTTL` 샘플링으로 TTL 없는 키 비율 |
| `docker` | `host`(GET-only 프록시 주소, `unix://` 거부), `containers`(비우면 전체), `target_map` | 컨테이너 상태·CPU·메모리·OOM·health, 연속 재시작 횟수. 재시작·이미지 변경 이벤트. `target_map`으로 컨테이너를 다른 대상에 귀속(예: `terselog-prod-app-1: terselog`) |
| `log` | `path`, `patterns`(기본 `\bERROR\b`), `max_line_bytes`(기본 2048) | 새 줄 중 패턴과 맞는 에러 수. 최근 에러 템플릿을 증거로 보관 |

메트릭 이름은 `disk.used_percent`, `mem.used_percent`, `mysql.connections_usage_percent`, `redis.memory_usage_percent`, `hikaricp.connections.pending`, `http.latency_ms`처럼 `<영역>.<이름>` 형식이며, 모든 대상에 생존 메트릭 `up`(1/0)이 있습니다.

**로그 메트릭:** `log.errors`는 **최근 60초 동안** 매칭된 에러 줄 수(수집 주기와 무관한 슬라이딩 윈도우), `log.errors_poll`은 한 번의 poll에서 읽은 수입니다. 따라서 `log.errors > 10, for: 1m`은 "분당 10건 초과가 1분간 지속"을 뜻합니다. 로그 파일을 읽을 수 없는 동안(없음, 권한 없음 등)에는 `log.errors`를 0으로 보고하지 않고 아예 보고하지 않으며(룰의 데이터 없음 처리가 적용됨), 읽을 수 없게 된 순간 한 번 Warn 로그(`log file unreadable: ...`), 다시 읽히면 Info 로그를 남깁니다. 시작 시 권한이 없던 파일이 나중에 읽히게 되면(예: `setfacl`) 기존 내용을 재생하지 않고 그 시점의 끝부터 읽습니다. 시작 후에 새로 생긴 파일만 처음부터 읽습니다.

**컨테이너 재시작:** `docker.restart_streak`은 컨테이너가 **10분 이상 조용한 적 없이 연달아** 다시 시작한 횟수입니다. 앱이 죽고 살아나기를 반복하면 매번 `up`·`docker.up` 룰의 `for`보다 빨리 살아나 그 룰로는 잡히지 않으므로, `docker.restart_streak >= 3` 같은 룰을 두세요. 마지막 재시작 뒤 10분 동안 다시 죽지 않으면 0으로 돌아가고, 그때 복구로 알립니다. `docker restart`도 세고, 새 컨테이너로 바뀌는 배포와 TerseWatch 시작 전의 재시작은 세지 않습니다. 10분보다 긴 간격으로 죽는 경우는 잡지 못합니다. `docker.restart_count`는 컨테이너가 새로 만들어질 때까지 계속 쌓이는 값이라 룰에 맞지 않습니다.

### 의존성(`depends_on`)

```yaml
- name: terselog
  type: http
  depends_on: [main-db, cache]
```

순환은 설정 로딩 시 거부됩니다. `main-db`와 `terselog`가 함께 장애면 하나의 인시던트로 묶여 `root cause: main-db / impact: terselog`로 알립니다.

### 룰(`rules`)

| 키 | 설명 |
| --- | --- |
| `name`, `metric` | 필수. `name`은 룰마다 달라야 합니다(같은 이름이 있으면 설정 오류) |
| `target` | 대상 이름 또는 `"*"`(그 메트릭이 있는 모든 대상) |
| `op`, `value` | `>`, `>=`, `<`, `<=`, `==`, `!=` |
| `for` | 조건이 이 시간 동안 지속돼야 발화 |
| `severity` | `critical`(기본) \| `warning` |
| `kind` | `threshold`(기본, 인시던트 발화) \| `trend`(예측 전용) |
| `within` | `trend` 전용, 기본 `24h` |

`kind: trend` 룰은 인시던트를 만들지 않습니다. 15분마다 최근 6시간 추세로 예측해, `value`에 `within` 안에 도달할 것으로 보이면 조기 경보를 보내고(룰·대상당 6시간에 한 번), 아침 리포트에도 반영됩니다.

룰 판정에서 알아 둘 점:

- **`for`는 그 메트릭의 수집 주기 단위로 올림됩니다.** 조건은 관측이 들어올 때만 평가하므로, 5분 주기(무거운 쿼리) 메트릭에 `for: 2m`을 주면 두 번째 관측, 즉 첫 관측 약 5분 뒤에 발화합니다. 15초 주기 메트릭의 `for: 1m`은 실제로 1분~1분 15초입니다.
- **대기(pending) 상태는 짧은 데이터 공백을 넘어 유지됩니다.** 조건이 참으로 관측된 뒤 그 메트릭이 1시간 미만 동안 들어오지 않다가 다시 참으로 관측되면, 공백 동안에도 계속 참이었던 것으로 보고 처음 관측 시각부터 `for`를 셉니다(예: 참 한 번 → 40분 공백 → 참이면 `for: 30m` 룰이 바로 발화). 1시간 넘게 관측되지 않은 대기 상태는 버립니다.
- **`데이터 없음으로 해제`는 TLS뿐 아니라 모든 룰에 적용됩니다.** 발화 중인 시계열이 1시간 동안 관측되지 않는데 대상은 계속 보고 중이면(생존 확인이 실패가 아님) 복구로 처리하고 복구 메시지에 `데이터 없음으로 해제`를 붙입니다. 예: DB 과부하로 MySQL 무거운 쿼리 수집이 계속 타임아웃되면, 그 쿼리에서 나오는 메트릭의 경보는 생존 확인이 정상인 한 1시간 뒤 이렇게 해제됩니다. 대상이 다운된 동안과 `target_down` 룰 자체는 데이터 없음으로 해제하지 않습니다.
- **`disk.used_percent`에 `kind: trend` 룰이 있으면 아침 리포트의 기본 디스크 예측(14일 안에 가득 참)을 대체합니다.** 리포트는 그 룰의 `value`와 `within`을 씁니다. 아래 예시(`within: 24h`)를 쓰면 3일 뒤 가득 찰 디스크는 리포트에서 경고하지 않으므로, 리포트에서 더 멀리 보고 싶으면 `within`을 길게(예: `336h`) 잡으세요. 실시간 조기 경보도 같은 `within`을 씁니다.

```yaml
- name: disk_trend
  target: host
  metric: disk.used_percent
  op: ">"
  value: 100
  kind: trend
  within: 24h
```

### TLS 인증서 만료

`https` `url`·`actuator_base`는 이미 하는 요청의 TLS 핸드셰이크에서 인증서 만료까지 남은 일수를 `http.tls_cert_days_left`(소수 일, 만료 후 음수, 라벨 `host=<호스트명>`, 443이 아닌 포트면 `host=<호스트명>:<포트>`)로 기록합니다. 추가 연결·요청은 없습니다. 리다이렉트가 있으면 거친 https 구간마다(예: `example.com` → `www.example.com`) 호스트별로 따로 기록합니다. 값은 갱신 때만 바뀌므로 호스트당 5분에 한 번만 기록하고, 처음 보는 호스트와 인증서가 바뀐 경우(갱신)는 바로 기록합니다. 검증하는 대상은 실제로 검증된 체인(leaf와 중간 인증서, 신뢰 저장소의 루트 제외)에서 가장 먼저 만료되는 것을 기준으로 하므로, 서버가 덧붙인 교차 서명 루트나 쓰이지 않는 중간 인증서는 세지 않습니다. `insecure_skip_tls` 대상은 검증 체인이 없어 서버가 보낸 leaf와 중간 인증서(자체 서명 루트 제외)를 기준으로 합니다. 핸드셰이크 전에 요청이 실패하면(검증 실패 포함) 기록하지 않고, 그때는 `target_down`이 알립니다. `actuator_base`가 https이면, `url`이 같은 호스트·포트를 https로 이미 확인하는 경우를 빼고 actuator 쪽에서도 기록합니다(`url`이 http여도 기록).

기록되던 호스트가 더 이상 나타나지 않으면(리다이렉트 대상 변경, URL 수정 등), 대상이 계속 응답하는 동안 그 시리즈가 1시간 관측되지 않을 때 경보를 복구로 처리합니다. 대상이 다운된 동안(생존 확인 실패)에는 데이터가 없다는 이유로 복구하지 않습니다.

```yaml
- name: tls_cert_expiring
  target: "*"
  metric: http.tls_cert_days_left
  op: "<"
  value: 14
  for: 0s
  severity: warning
```

아침 리포트에는 30일 안에 만료되는 호스트를 `🔒 인증서 만료` 섹션에 남은 일수가 짧은 순으로 표시합니다(`example.com 12일 남음`, 만료면 `만료됨`). 남은 일수는 가장 최근 기록값에서 그 뒤 지난 시간을 빼서 계산하므로, 만료 후 검증 실패로 기록이 끊긴 인증서도 `만료됨`으로 나옵니다. 최근 기록이 raw 보존 기간(기본 48시간) 안에 있는 호스트만 표시하며, 해당 호스트가 없으면 섹션이 나오지 않습니다.

### 보존(`retention`)

| 키 | 기본값 | 비고 |
| --- | --- | --- |
| `raw` | `48h` | 원시 메트릭 |
| `rollup_5m` | `15d` | **최소 8일**(지난주 같은 시각 ±15분 비교용). 그보다 짧으면 설정 오류 |
| `rollup_1h` | `90d` | 24시간 rolling 평균·리포트 |
| `changes` | `30d` | 변경 이벤트 |
| `evidence_blobs` | `90d` | 대용량 증거 원문만 정리. 인시던트 기록과 해결 메모는 삭제하지 않음 |

`raw`는 에러 로그 줄에도 적용되며(그와 별개로 최신 50,000줄 상한), `changes`는 알림 쿨다운 기록에도 적용됩니다. raw 메트릭은 아직 5분 rollup에 반영되지 않은 구간은 보존 기간이 지나도 지우지 않습니다.

**디스크 용량 산정**: 기본 보존 기간에서 시계열(대상 × 메트릭 × 라벨 조합) 하나당 약 **0.6 MiB**입니다(측정: 900개 시계열 ≈ 550 MiB, raw 48% · 5분 34% · 1시간 18%). 예: 시계열이 200개면 200 × 0.6 MiB ≈ **120 MiB**, 1,000개면 약 **600 MiB**에서 더 늘지 않습니다(WAL 파일 수십 MiB 별도). 실제 시계열 수는 `sqlite3 /var/lib/tersewatch/tersewatch.db "SELECT COUNT(*) FROM series"`로 확인하세요. 파일은 보존 정리로 빈 페이지를 재사용하며 정체할 뿐 **줄어들지는 않습니다**(줄이려면 VACUUM, 아래 "데이터와 마이그레이션").

### 인시던트(`incident`)

| 키 | 기본값 | 설명 |
| --- | --- | --- |
| `change_lookback` | `6h` | 인시던트 직전 몇 시간의 변경 이벤트를 붙일지 |
| `metric_window` | `10m` | 증거로 저장할 전후 메트릭 윈도우(±) |
| `similar_limit` | `3` | 유사 과거 인시던트 수(0~3) |
| `remind_every` | `0`(끔) | 열린 인시던트 리마인더 주기(최소 `10m`) |

#### 경고가 큰 장애로 바뀔 때

열린 인시던트에 새 알림이 묶이면 보통 1차 알림 메시지를 수정하기만 합니다. 수정은 휴대폰에 새 알림을 울리지 않으므로, **경고(`warning`)로만 알린 인시던트에 심각(`critical`) 알림이 더해지면** 1차 알림에 대한 답장으로 새 메시지를 보냅니다.

```text
🚨 #42 경고에서 심각으로 바뀜
root cause: main-db / impact: terselog
- 🔴 target_down: terselog 응답 없음 (30초 지속)
상세: /incident 42
```

- 이미 심각으로 알린 인시던트에 심각 알림이 더 붙는 것은 연쇄 장애를 묶는 정상 동작이라 메시지 수정만 합니다.
- 심각 알림이 모두 풀리고 경고만 남았다가 다시 심각해지면 또 보냅니다(인증서 만료 경고처럼 며칠씩 열려 있는 인시던트). 경고가 남아 있는 동안 심각 알림이 풀린 것은 1차 알림의 수정으로만 보이고, 복구 메시지는 모든 알림이 풀렸을 때 나갑니다.
- root cause가 음소거 중이면 보류했다가 음소거가 끝난 뒤에도 심각 알림이 남아 있을 때 보냅니다. 모든 채널에서 전송이 실패하면 1차 알림과 같은 간격(1분, 2분, 이후 5분)으로 다시 보냅니다. 단, 보내지 못한 채 TerseWatch가 재시작되면 이미 알린 것으로 봅니다.

#### 장기 인시던트 리마인더(`remind_every`)

`remind_every: 2h`이면 복구되지 않은 인시던트에 발생 시각부터 2시간, 4시간, … 마다 1차 알림에 대한 **답장**으로 리마인더를 보냅니다(메시지 ID가 없는 채널, 그리고 1차 알림 전송에 실패해 메시지 ID가 없는 채팅방은 일반 메시지). `현재:`에는 발생 중인 알림 중 하나를 root cause 우선으로 보여 주며, 값은 리마인더를 보내는 시점에 저장된 그 시계열의 **최신 값**입니다(감지 시점 값이 아님). 나머지는 `외 N건`으로 셉니다. 해결 메모가 없을 때만 `/resolve` 안내가 붙습니다.

```text
⏰ #42 2시간째 지속 중 — 원인: main-db (영향: terselog) · 현재: mysql.connections_usage_percent 97% > 85%
해결 방법을 남겨 주세요: /resolve 42 <메모>
```

- 음소거(`/mute`, root cause 대상의 대상별 음소거) 중인 시각의 리마인더는 **건너뛰며** 나중에 몰아 보내지 않습니다. 음소거 여부는 보내는 시점의 root cause로 판단합니다.
- 1차 알림이 음소거로 보류되었거나 전송에 실패해 한 번도 전달되지 않은 인시던트에는 리마인더를 보내지 않습니다. 음소거가 끝나면 리마인더 대신 1차 알림 전체가 나갑니다(아래 "음소거 중 생긴 인시던트").
- 병합으로 발생 시각이 앞당겨져도 리마인더 간격은 `remind_every`보다 좁아지지 않습니다(다음 회차는 새 발생 시각 기준 주기 중 직전 리마인더 + `remind_every` 이후의 첫 회차).
- 복구·병합되면 더는 보내지 않고, 복구 메시지 뒤에 리마인더가 오는 일은 없습니다.
- 재시작 후에는 발생 시각 기준 다음 주기부터 이어갑니다. 꺼져 있는 동안 놓친 리마인더는 보내지 않고, 재시작 후 아직 다시 확인되지 않은 알림만 남은 인시던트는 그 회차를 건너뜁니다. 다시 확인되지 않은 알림은 `현재:`에 보이지도, `외 N건`에 세지도 않습니다.

### Telegram(`telegram`)

| 키 | 설명 |
| --- | --- |
| `token_env` | 봇 토큰 환경 변수 이름(기본 `TERSEWATCH_TELEGRAM_TOKEN`) |
| `chat_ids` | 알림을 보낼 chat ID 목록(최소 1개, 비어 있으면 시작 거부) |
| `allowed_chat_ids` | 봇 명령을 받을 chat ID. 생략하면 `chat_ids` |
| `allowed_user_ids` | 선택. 지정하면 허용 chat 안에서도 이 사용자 ID(`from.id`)만 명령 가능. 비우면 허용 chat의 모든 멤버 |
| `api_base` | Bot API 주소(기본 `https://api.telegram.org`). 테스트용 가짜 서버나 Bot API 프록시를 쓸 때만 바꿉니다 |

### AI(`ai`)

| 키 | 기본값 | 설명 |
| --- | --- | --- |
| `api_key_env` | `ANTHROPIC_API_KEY` | 값이 비어 있으면 AI 비활성화 |
| `model` | `claude-sonnet-5-5` | 시작 시 키·모델을 한 번 확인합니다(아래) |
| `input_token_budget` / `output_token_budget` | `8000` / `1024` | 입력은 우선순위대로 축약(룰·토폴로지 > 최근 변경 > 평소 값 > 유사 인시던트 > 락·쿼리 > 에러 로그) |
| `rate_per_hour` / `max_concurrent` / `timeout` | `20` / `1` / `60s` | 호출 상한 |
| `delay` | `20s` | 1차 알림 후 AI 분석을 시작하기까지 대기 |
| `extra_mask_patterns` | 없음 | 추가 마스킹 정규식(매치 전체를 `<masked>`로) |

#### AI 키·모델 확인과 호출 로그

- **시작 시 확인**: 키가 있으면 데몬은 시작 직후 백그라운드에서 모델 정보를 한 번 조회합니다(최대 15초, 토큰 과금 없음, 알림을 막지 않음). 키가 거부되거나(401) 권한이 없거나(403) 모델 이름이 틀리면(404) `AI key or model rejected: AI analysis will fail until fixed`를 Error로 남기고 `hint`에 고칠 곳을 적습니다. 그 밖의 실패(네트워크, 5xx)는 Warn입니다. AI가 안 돼도 데몬은 규칙 기반 알림으로 계속 동작합니다. `tersewatch check`로 미리 확인할 수 있습니다.
- **실행 중 실패**: 분석 호출이 401/403/404로 실패하면 `AI analysis failed`를 Error(`status`, `hint` 포함)로, 429·5xx·타임아웃은 Warn으로 남깁니다.
- **호출마다 한 줄**: 성공한 분석마다 Info `AI call`에 `incident`, `model`, `input_tokens`, `output_tokens`, `stop_reason`, `duration`, `structured`, `citations`가 남습니다. 비용 추적과 `stop_reason: max_tokens`(출력 한도 초과) 확인에 씁니다. 예: `journalctl -u tersewatch -o cat | jq 'select(.msg=="AI call")'`.

### 리포트·하트비트·변경 감시

```yaml
report:            # 아침 헬스 리포트
  enabled: true
  at: "08:30"
  timezone: Asia/Seoul   # 생략 시 서버 로컬 시간

heartbeat:         # 외부 dead-man's switch (예: Healthchecks.io)
  url_env: HEALTHCHECK_URL
  interval: 1m     # 이 주기로 URL에 GET. 끊기면 외부 서비스가 알림
  fail_after: 3    # 자체 경로 연속 실패 N회부터 <url>/fail 로 보고

change:
  deploy_marker_file: /var/lib/tersewatch/deploy-markers.jsonl
  watch_files:     # mtime만 감시(내용은 읽지 않음) → config_change 이벤트
    - target: terselog
      path: /etc/terselog/application.yml   # 예시. tersewatch 사용자가 닿을 수 있는 경로
```

하트비트는 `url_env`가 지정되고 그 환경 변수에 값이 있을 때만 동작합니다.

#### 자체 오류 감지(알림이 조용히 멈추는 경우)

프로세스가 살아 있어도 봇 토큰이 폐기·차단되거나, 봇이 알림 대화방에서 쫓겨나거나(모든 Telegram 발송 실패), SQLite 쓰기가 실패하면(디스크 가득 참, 읽기 전용 FS) 알림이 조용히 멈출 수 있습니다. TerseWatch는 세 구성 요소의 연속 실패를 따로 셉니다.

- `telegram`: 재시도까지 끝난 발송·수정 결과. 여러 chat 중 하나라도 받으면 성공, 메시지 수정의 400(삭제된 메시지 등)도 성공으로 봅니다. 401/403/429·5xx·연결 실패는 실패입니다(429도 실패로 셉니다). 종료 중 취소된 요청은 세지 않으며, 다른 chat의 실제 오류는 그대로 셉니다. 폴링 성공은 이 값을 초기화하지 않으므로, 토큰은 유효하지만 봇이 알림 대화방에서 쫓겨난 경우(발송 403)도 감지합니다.
- `telegram_token`: 봇의 `getUpdates` 폴링. 알림이 없는 조용한 시간에도 토큰 폐기를 알아채기 위한 것입니다. 401/403/404(토큰 무효·폐기)는 실패, 성공한 폴링은 성공(이 구성 요소만 초기화)이며 연결 오류·타임아웃·409·429·5xx는 일시적이라 세지 않습니다.
- `storage`: 수집 결과 저장(쓰기)만. 실제로 쓸 것이 있는 결과만 셉니다(변경 없는 주기의 빈 결과는 성공으로 치지 않음). 조회는 세지 않습니다.

어느 구성 요소든 `heartbeat.fail_after`회(기본 3) 연속 실패하면 하트비트가 정상 핑 대신 `<url>/fail`(Healthchecks.io 규칙)에 POST하고, 본문에 원인(마스킹·1000바이트 이하, 토큰 제거)을 담습니다. 오류 문구는 자르기 전에 마스킹합니다. 실패 중인 구성 요소가 모두 한 번씩 성공하면 다시 정상 핑으로 돌아갑니다. `telegram`·`telegram_token`이 아닌 구성 요소가 실패로 바뀌면 Telegram으로 알리고(음소거와 무관), 해소되면 다시 알립니다. 실패 알림은 구성 요소마다 30분에 한 번까지이며(그 안에 다시 실패하면 30분이 지난 뒤에도 실패 중일 때 알림), 해소 알림은 실패 알림을 보낸 경우에만 보냅니다.

```text
⚠️ TerseWatch 자체 오류: storage — <마지막 오류> (알림 기록이 저장되지 않고 있습니다)
✅ TerseWatch 자체 오류 해소: storage
```

로그에는 전환 시점에만 Warn(실패 시작)·Info(해소) 한 줄씩 남깁니다.

## 환경 변수

| 변수 | 필수 | 설명 |
| --- | --- | --- |
| `TERSEWATCH_TELEGRAM_TOKEN` | 필수 | 봇 토큰(`telegram.token_env`로 이름 변경 가능). 없으면 시작 실패 |
| `ANTHROPIC_API_KEY` | 선택 | Claude API 키(`ai.api_key_env`). 없으면 AI 비활성화 |
| `mysql.dsn_env`가 가리키는 변수 | mysql 대상마다 | 예: `MAIN_DB_DSN=tersewatch:pw@tcp(127.0.0.1:3306)/` |
| `redis.username_env` / `password_env`가 가리키는 변수 | 설정에 적었다면 필수 | ACL 사용자 이름 / 비밀번호. 설정이 이름을 적었는데 비어 있으면 시작 거부 |
| `heartbeat.url_env`가 가리키는 변수 | 선택 | 하트비트 URL(비밀 UUID 포함). 설정이 이름을 적었는데 비어 있으면 하트비트 없이 시작하고 `WARN`/Warn 로그 |

비밀 값은 로그·에러 메시지·AI 입력에 남기지 않습니다. systemd에서는 [`deploy/tersewatch.env.example`](deploy/tersewatch.env.example)을 `/etc/tersewatch/tersewatch.env`(root, 0600)로 복사해 채웁니다.

## 감시 대상 쪽 준비

### MySQL/MariaDB 읽기 전용 계정

[`deploy/mysql-readonly.sql`](deploy/mysql-readonly.sql). 수집기는 `SHOW GLOBAL STATUS/VARIABLES`, `SELECT @@performance_schema`와 `information_schema.PROCESSLIST`·`INNODB_TRX`·`INNODB_LOCK_WAITS`, `performance_schema.data_lock_waits`·`data_locks`만 조회하므로 필요한 권한은 두 가지입니다.

지원 버전과 락 대기 증거의 출처:

| 서버 | 락 대기 증거 | 서버 측 실행 시간 상한 |
| --- | --- | --- |
| MySQL 8.x | `performance_schema.data_lock_waits`(대기·차단 스레드, 테이블). `performance_schema=OFF`면 `INNODB_TRX`의 `LOCK WAIT` 행(대기 스레드만, 차단 스레드는 알 수 없음으로 표시) | `MAX_EXECUTION_TIME` 힌트 |
| MySQL 5.7.8+ | `information_schema.INNODB_LOCK_WAITS`(대기·차단 스레드) | `MAX_EXECUTION_TIME` 힌트(5.7.8부터) |
| MariaDB 10.x/11.x | `information_schema.INNODB_LOCK_WAITS` | `SET STATEMENT max_statement_time ... FOR` |

출처는 처음 한 번 감지해 캐시합니다. 어느 출처도 읽을 수 없으면(예: `PROCESS` 권한 없음) 증거에 "락 대기 없음"이 아니라 `unknown`으로 적습니다.

```sql
CREATE USER 'tersewatch'@'%' IDENTIFIED BY '...' WITH MAX_USER_CONNECTIONS 4;
GRANT PROCESS ON *.* TO 'tersewatch'@'%';
GRANT SELECT ON performance_schema.* TO 'tersewatch'@'%';
```

`@` 뒤는 DSN의 주소가 아니라 **DB 서버가 보는 접속 주소**입니다. DB가 Docker 안에 있고 포트를 `127.0.0.1`에만 열었으면 Docker 네트워크의 주소(`172.x.0.1`)로 보여 `'127.0.0.1'` 계정은 거부됩니다. 그래서 `'%'`를 쓰고, 외부 접근은 포트를 `127.0.0.1`에만 여는 것으로 막습니다. DB를 서버에 직접 설치했다면 `'127.0.0.1'`로 좁히세요.

연결 한도 4는 데몬 2개와, 데몬이 켜진 동안 돌리는 `tersewatch check` 2개입니다(각 프로세스의 풀은 `max_conns`로 1~2개를 넘지 않습니다). 한도가 2인 계정으로 데몬을 켠 채 `check`를 돌리면 DB가 정상이어도 `max_user_connections` 오류로 `FAIL`이 나옵니다. 이미 만든 계정은 `ALTER USER 'tersewatch'@'%' WITH MAX_USER_CONNECTIONS 4;`로 늘리세요.

애플리케이션 스키마 권한과 `REPLICATION CLIENT`는 필요 없습니다. `PROCESS`가 없으면 실행 중 쿼리·트랜잭션 지표가 비게 됩니다. MySQL·Redis·Docker의 생존 확인이 실패하면 그 이유(인증 실패, `NOPERM`, connection refused 등)를 첫 실패와 이유가 바뀔 때 Warn 로그(`mysql liveness ping failed` / `redis liveness ping failed` / `docker liveness ping failed`)로, 회복하면 Info 로그로 남깁니다. 설치 첫날 "다운" 알림이 오면 이 로그부터 보세요.

### Redis 읽기 전용 ACL 사용자

[`deploy/redis-acl.txt`](deploy/redis-acl.txt). 명령 목록은 클라이언트 측 allowlist(`internal/collector/redis/guard.go`)와 같고, 둘 다 수집기가 실제로 보내는 명령만 담습니다(Redis 7+, 6.x용 줄은 파일 참고). 통합 테스트는 이 파일의 줄을 그대로 실행합니다.

```text
ACL SETUSER tersewatch reset on >CHANGE_ME resetchannels %R~* -@all +ping +info +slowlog|get +slowlog|len +scan +pttl +select +hello +auth
```

`DBSIZE`·`TTL`·`TYPE`·`MEMORY USAGE`·`CONFIG GET`은 보내지 않으므로 허용하지 않습니다(키 수와 `maxmemory`는 `INFO`에서 읽음). 설정: `username_env`, `password_env`.

`ACL SETUSER`로 만든 계정은 저장하지 않으면 재시작 때 사라집니다(`ACL SAVE` 또는 `CONFIG REWRITE`). 설정 파일 없이 도는 Docker의 Redis는 둘 다 되지 않으므로 `redis-server --user tersewatch …` 실행 인자로 주세요(파일의 예시 참고).

**`maxmemory 0`(무제한, 직접 설치한 Redis의 기본값)**: 한도가 없으므로 `redis.memory_usage_percent`를 보고하지 않고, 처음 확인할 때 Warn 로그 `redis maxmemory is 0 (unlimited): redis.memory_usage_percent is not reported; set maxmemory or alert on redis.used_memory`를 한 번 남깁니다. 이 경우 `redis.memory_usage_percent` 룰은 발화하지 않으니 `maxmemory`를 설정하거나 `redis.used_memory`(바이트)에 룰을 거세요.

### Docker: GET-only socket proxy

[`deploy/docker-socket-proxy.compose.yml`](deploy/docker-socket-proxy.compose.yml). `tecnativa/docker-socket-proxy`를 `CONTAINERS=1`, `POST=0`으로 `127.0.0.1:2375`에만 엽니다. TerseWatch는 `/_ping`, `/containers/json`, `/containers/{id}/json`, `/containers/{id}/stats`만 GET하며, 설정에서 `unix://` 소켓을 직접 지정하면 거부합니다.

```yaml
docker:
  host: tcp://127.0.0.1:2375
```

### Spring Actuator

`actuator_base`를 쓰려면 애플리케이션에서 `health`, `metrics` 엔드포인트를 노출해야 합니다(`management.endpoints.web.exposure.include=health,metrics`).

- **health 구성 요소**: 장애 증거에 `db`·`redis`·`diskSpace` 같은 구성 요소별 상태를 담으려면 `management.endpoint.health.show-components=always`가 필요합니다(또는 `show-details=always`). 없으면 증거는 전체 상태(`DOWN` 등)만 남습니다.
- **`http.server.requests.p95_ms`는 전체 요청의 p95가 아닙니다.** 퍼센타일(`phi:0.95`)이 발행될 때만 수집되며, Actuator `/metrics` 엔드포인트가 uri·method·status 태그 조합마다 있는 p95 값을 **합산**해 돌려주므로(최댓값만 `max`), 활성 시계열이 N개면 대략 N개 p95의 합입니다. 절대값보다 평소 대비 추세 신호로 보고, 정확한 엔드포인트별 p95는 애플리케이션의 Prometheus 지표에서 확인하세요.

### 배포 마커 (`deploy-mark`)

배포 스크립트 끝에서 호출하면 `change.deploy_marker_file`에 JSON 한 줄(`ts`, `target`, `version`, `commit`)을 추가합니다. 네트워크 포트를 열지 않고, 데몬이 파일을 tail해 `deploy` 변경 이벤트로 저장합니다. 예시: [`deploy/deploy-mark.example.sh`](deploy/deploy-mark.example.sh).

```bash
sudo -u tersewatch /usr/local/bin/tersewatch deploy-mark \
  -config /etc/tersewatch/config.yaml -target terselog -version v1.4.2 -commit abc123
```

`-target`은 설정에 있는 대상 이름이어야 합니다. `-file <경로>`를 주면 설정을 읽지 않고 그 파일에 씁니다. 마커 파일이 데이터 디렉터리(tersewatch 사용자 소유)에 있으므로 tersewatch 사용자로 실행합니다.

## Telegram 봇 설정

1. Telegram에서 **@BotFather** → `/newbot`으로 봇을 만들고 토큰을 `TERSEWATCH_TELEGRAM_TOKEN`에 넣습니다.
2. 봇을 알림받을 그룹에 초대하고(또는 1:1 대화 시작) 아무 메시지나 보낸 뒤, 데몬을 켜기 **전에** `https://api.telegram.org/bot<토큰>/getUpdates`에서 `message.chat.id`(그룹은 음수, 슈퍼그룹은 `-100…`)와 보낸 사람의 `message.from.id`를 확인합니다. 데몬이 돌고 있으면 업데이트를 먼저 가져가 보이지 않습니다.
3. `telegram.chat_ids`에 chat ID를 넣습니다. 명령을 받을 chat을 따로 두려면 `allowed_chat_ids`, 특정 사람만 명령(`/resolve`, `/mute` 등)을 쓰게 하려면 `allowed_user_ids`를 지정합니다.
4. 그룹의 privacy mode(BotFather `/setprivacy`, 기본 `Enable`)를 정합니다. 켜져 있으면 그룹에서 봇에게 오는 것은 봇을 지정한 명령(`/status@봇이름`), 봇 알림에 **답장**으로 보낸 메시지, 그리고 봇이 그룹에서 마지막으로 메시지를 보낸 봇일 때의 `/status` 같은 맨 명령뿐입니다. 그래서 CI·배포 봇 등 다른 봇이 함께 있는 그룹에서는 맨 `/status`가 도착하지 않을 수 있으니 `/status@봇이름`(명령 메뉴·자동 완성이 넣어 주는 형식)을 쓰고, `#42 더 자세히` 같은 일반 메시지는 알림에 답장으로 보내야 합니다. 일반 메시지에도 항상 반응하게 하려면 `/setprivacy`를 `Disable`로 두고 봇을 그룹에서 내보냈다가 다시 초대합니다. 데몬은 시작할 때 privacy mode가 켜져 있으면 이 내용을 경고 로그로 한 번 남깁니다.

허용 목록 밖의 chat·사용자, 다른 봇이 보낸 메시지는 응답 없이 무시합니다. 허용 목록 밖 chat에서 명령(`/…`, `#42`)이 오면 chat마다 한 번 `ignoring commands from a chat that is not allowlisted` 경고 로그에 그 chat ID를 남기므로(메시지 내용은 남기지 않음) chat ID를 잘못 넣었을 때 로그에서 올바른 ID를 확인할 수 있습니다. 시작 전 60초보다 오래된 대기 메시지는 실행하지 않습니다.

**그룹이 슈퍼그룹으로 바뀐 경우**: 일반 그룹은 공개 전환, 새 멤버에게 이전 기록 공개, 일부 관리자 설정 변경, 200명 초과 등으로 슈퍼그룹이 되며 chat ID가 `-100…`으로 바뀝니다. 그 뒤 옛 ID로 보내는 알림은 실패하고, 데몬은 chat마다 한 번 `telegram group chat was upgraded to a supergroup` 오류 로그에 새 ID(`new_chat_id`)와 `set telegram.chat_ids to <새 ID>` 안내를 남깁니다(자체 고장 사유에도 포함). 허용 목록은 보안 경계이므로 새 ID로 자동 전환하지 않습니다. `telegram.chat_ids`(따로 둔 경우 `allowed_chat_ids`도)를 새 ID로 바꾸고 재시작합니다.

### 봇 명령

| 명령 | 설명 |
| --- | --- |
| `/status` | 음소거 상태, 진행 중 인시던트, 발생 중 알림, 대상별 상태 |
| `/incident 42` 또는 `#42 더 자세히` | 저장된 증거로 AI 재분석해 답장. AI가 꺼져 있으면 그 사실과 저장된 증거 요약을 답장. 동시 2건, 대기 4건까지 |
| `/resolve 42 <해결 메모>` | 해결 방법 기록(최대 500자, **여러 줄 가능**). 여러 번 남길 수 있고 최신 메모가 대표. 이후 유사 인시던트 알림과 AI 입력에 재사용 |
| `/mute 30m` | 전체 알림 음소거(인자 없으면 30분, 최대 7일, `10m`·`2h`·`1d`·`30분`·`2시간`, 띄어 쓴 `1시간 30분`·`1h 30m`도 가능) |
| `/mute main-db 1h` | 대상 하나만 음소거(시간 생략 시 30분, 순서 무관: `/mute 1h main-db`). 설정의 대상 이름과 정확히 같은 단어는 항상 대상으로 봅니다. 설정에 없는 대상이면 대상 목록을 답장 |
| `/unmute` | 전체·대상별 음소거 모두 해제(음소거 중인 것이 없으면 `음소거 중인 알림이 없습니다.`) |
| `/unmute main-db` | 그 대상 음소거만 해제(전체 음소거는 유지) |
| `/help` | 명령 목록 |

그룹에서 `/mute@다른봇`처럼 다른 봇을 지정한 명령은 무시합니다. 봇은 시작할 때 `getMe`로 자기 username(대소문자 무시)과 privacy mode를 확인합니다. 네트워크가 아직 올라오지 않아 실패하면 그동안 `@`가 붙지 않은 명령만 받고, 이후 폴링이 성공할 때 다시 확인합니다(15초에서 두 배씩 최대 5분 간격). 채널 이름으로 보낸 메시지(`sender_chat`), 연결된 채널에서 토론 그룹으로 자동 전달된 게시물(`is_automatic_forward`, Telegram 서비스 계정 777000)은 `allowed_user_ids` 설정과 관계없이 무시합니다. 익명 관리자로 보낸 메시지도 여기에 해당하므로 명령은 본인 계정으로 보내야 합니다.

음소거 중에도 탐지·증거 저장·인시던트 기록은 계속되며, 새 인시던트의 1차 알림·심각 전환 알림·리마인더·조기 경보 발송만 멈춥니다(이미 1차 알림이 나간 인시던트의 복구 메시지는 아래처럼 항상 보냅니다). 봇 답장, 이미 보낸 메시지의 AI 분석 덧붙이기, 아침 리포트는 음소거되지 않습니다.

#### 대상별 음소거

- 인시던트의 첫 알림·심각 전환 알림·리마인더는 전체 음소거 중이거나 **root cause 대상**이 음소거돼 있으면 보내지 않습니다. 판단은 보내는 순간의 root cause로 합니다(감지 직후 root cause가 재지정되면 새 root cause 기준). 첫 알림을 보내지 않은 인시던트는 AI 자동 분석·후속 메시지도 없습니다(이미 보낸 메시지의 수정은 전체 음소거와 같이 계속됨). 영향(impact) 대상만 음소거된 경우에는 막지 않습니다. 예: `terselog`를 음소거해도 `root cause: main-db / impact: terselog` 인시던트는 그대로 알립니다.
- 음소거된 대상의 조기 경보도 보내지 않습니다.
- **음소거 중 생긴 인시던트**(1차 알림 보류): 인시던트는 기록되고 `/status`·`/incident`에 보입니다. 인시던트가 열려 있는 동안 음소거가 끝나면(만료, `/unmute`, `/unmute <대상>`) 늦어도 1분 안에, 또는 다음 리마인더 회차에 **1차 알림 전체**(증거·평소 값·AI 분석 포함, 이후 수정·복구 답장 대상)를 보냅니다. 끝내 전달되지 않고 복구되면 리마인더도 복구 메시지도 보내지 않습니다. 재시작하면 음소거가 풀리므로, 1차 알림이 전달되지 않은 채 복원된 인시던트는 알림이 다시 확인되면 1차 알림을 보냅니다.
- **1차 알림 전송 실패**: 모든 채널에서 실패하면(429, 5xx, 네트워크 오류) 인시던트가 열려 있는 동안 1분, 2분 뒤, 그 뒤로는 5분마다 **1차 알림 전체**를 다시 보냅니다(`first alert not delivered to any channel; will retry` 경고 로그). 전달되면 AI 분석도 그때 시작합니다. 끝내 전달되지 않고 복구되면 리마인더도 복구 메시지도 보내지 않습니다. 이미 보낸 메시지의 수정(AI 분석 덧붙이기, 영향 대상 추가 등)이 실패해도 같은 간격으로 다시 수정하며, 메시지가 삭제된 경우처럼 Telegram이 400으로 거절한 수정은 다시 시도하지 않습니다.
- **복구는 항상 마무리**: 1차 알림이 한 번이라도 전달된 인시던트의 복구 메시지는 그 뒤 전체 음소거나 root cause 대상 음소거가 걸려도 보냅니다. 음소거는 새 알림, 심각 전환 알림, 리마인더만 보류합니다.
- 종료 시각은 `report.timezone`(없으면 데몬 로컬 시간대)으로 표시하고, `/status` 맨 위에 `🔕 전체 음소거 ~14:30`, `🔕 main-db ~15:00`처럼 보입니다(오늘이 아니면 `12-21 15:00`).
- 음소거는 메모리에만 있어 **재시작하면 모두 풀립니다**. 만료된 음소거는 조회할 때 정리됩니다.

```text
/resolve 42 커넥션 풀 20→40으로 증설
v1.4.2의 N+1 쿼리는 다음 배포에서 수정 예정
```

## 메시지 형태

아래는 `internal/notify/render.go` 등의 실제 렌더링 형식을 따른 예시입니다(값은 가상).

**1차 알림** (탐지 약 1초 내):

```text
🚨 인시던트 #42 [심각]
root cause: main-db / impact: terselog

발생 룰:
- 🔴 db_connections_high: main-db mysql.connections_usage_percent 97% > 85% (2분 지속)
- 🔴 target_down: terselog 응답 없음 (30초 지속)

평소 대비:
- main-db mysql.connections_usage_percent 97%, 평소 31% (지난주 같은 시각) · 24h 평균 28%

최근 변경:
- 2h 전 terselog 배포 v1.4.2 (abc1234)
- 2h 전 terselog 이미지 v1.4.1→v1.4.2

유사 인시던트:
- #31과 비슷함 · 지속 25m — 해결: 커넥션 풀 20→40

증거 9건 (E1–E9) · 상세: /incident 42
```

증거 수집이 끝나기 전에는 끝에 `(증거·평소 값 수집 중… 곧 갱신됩니다)`가 붙고, 수집되면 같은 메시지가 수정됩니다. 평소 값 데이터가 없으면 `(비교 데이터 부족)`, 변경이 없으면 `최근 변경: 없음`으로 표시합니다.

**AI 분석** (API 키가 있을 때, `ai.delay` 후 같은 메시지에 `editMessageText`로 덧붙음):

```text
🤖 AI 분석
원인: v1.4.2 배포 이후 main-db 커넥션 사용률 급증으로 terselog 헬스체크 실패
확신도: 중간
근거:
- [E3] 커넥션 사용률 97%, 평소 31%
- [E5] 2시간 전 terselog v1.4.2 배포
추측 (증거로 확인되지 않음):
- (추측) 새 버전의 커넥션 반환 누락
응급조치:
- terselog v1.4.1로 롤백
근본 수정:
- 애플리케이션 코드 확인 필요(관련 변경: 배포 v1.4.2), 커넥션 풀 설정 검토
```

증거가 부족하면 `🤖 AI 분석: 판단 어려움` + `추가로 확인할 것:` 목록이, 구조화 응답 파싱에 실패하면 `🤖 AI 분석 (구조화 실패)`와 원문(길이 제한)이 붙습니다. 입력에 없는 증거 ID 인용은 버리고, 유효 인용이 없으면 확신도를 `낮음`으로 내립니다. AI 호출이 실패해도 1차 알림은 그대로 유지됩니다.

**복구:**

```text
✅ 복구 #42 — root cause: main-db / impact: terselog
지속 시간: 18m
해결 방법을 남겨 주세요: /resolve 42 <메모>
```

(해결 메모가 이미 있으면 마지막 줄은 없습니다.)

**조기 경보** (`kind: trend` 룰):

```text
⚠️ 조기 경보: host 디스크 사용률{path=/var} 91% → 약 5시간 후 100% 도달 예상 (규칙 disk_trend)
```

**아침 헬스 리포트** (`report.at`):

```text
☀️ TerseWatch 헬스 리포트 (2026-12-21 08:30 KST)

⚠️ 조기 경보 2건
- host[/var] 디스크 사용률 91% · 하루 +4.2%p → 약 2일 후 100% 도달 예상
- terselog 커넥션 풀 대기 발생 (24h 최대 7건)

정상
- host 메모리 62% · 하루 +0.3%p
- cache TTL 없는 키 비율 12% (샘플 기준)
- main-db 슬로우 쿼리 24h 3건 (전일 4건)
```

리포트는 디스크 고갈 예측, 메모리 증가 추세, HikariCP 커넥션 풀 대기, TTL 없는 Redis 키 비율, 슬로우 쿼리 증가를 다루며, 진행 중 인시던트가 있으면 `진행 중 인시던트 N건: #42`, 데이터가 모자라면 `데이터 부족: …` 줄이 붙습니다.

## 안전 보장

모니터링 도구가 장애를 만들지 않도록 코드 수준에서 강제합니다.

- **읽기 전용**: MySQL은 `SELECT`/`SHOW` 외 문장을 드라이버에 넘기기 전에 거부하고, 서버 측 실행 시간 상한(`MAX_EXECUTION_TIME` / MariaDB `max_statement_time`)을 붙입니다. Redis는 모든 명령(go-redis 핸드셰이크 포함)을 allowlist 훅으로 검사하며 `SCAN`은 `COUNT` 필수(≤1000), `KEYS`·`CLIENT LIST`·쓰기 명령은 불가. 서버 쪽 읽기 전용 계정/ACL은 두 번째 방어선입니다.
- **커넥션 풀 1~2**: `max_conns`는 1~2만 허용(2면 1개를 생존 확인용으로 예약).
- **Docker GET-only**: socket proxy 경유 GET만, 원시 소켓 설정 거부.
- **AI 전송 전 마스킹**: 증거·변경 상세·배포 마커·해결 메모·유사 인시던트 요약 전부가 마스킹을 통과한 뒤에만 전송됩니다(SQL 문자열 리터럴, 자격 증명 URL/DSN, 토큰·키, 이메일, 주민등록번호, 카드·전화번호, 루프백 외 IP 등 + `extra_mask_patterns`).
- **AI 호출 상한**: 시간당 횟수, 동시성, 타임아웃, 토큰 예산. AI 실패는 알림을 막지 않습니다.
- **장애 격리**: 수집기마다 타임아웃이 있고, 한 수집기·저장·AI의 실패가 다른 수집기나 1차 알림을 멈추지 않습니다.
- **봇 접근 제어**: 허용 chat ID(+선택적 사용자 ID) 외에는 무응답. 봇 토큰(API URL에 포함)·API 키·DSN은 로그에 남기지 않습니다.
- **파일**: 로그는 tail로 새 줄만 읽고, `watch_files`는 mtime만 봅니다.

## 리소스

가벼운 설정에서 측정한 값: RSS 약 **21–24 MB**, CPU 약 **0.35%**, 바이너리(`-s -w`) 약 **20 MB**. 목표는 메모리 < 50MB, CPU ~1%이며, systemd 유닛의 `MemoryMax=128M`은 폭주 방지용 안전장치입니다.

## 운영

### systemd 설치

[`deploy/tersewatch.service`](deploy/tersewatch.service) 상단 주석에 설치 명령이 있습니다. 요약:

```bash
sudo useradd --system --home-dir /var/lib/tersewatch --shell /usr/sbin/nologin tersewatch
sudo install -m 0755 bin/tersewatch /usr/local/bin/tersewatch
sudo install -d -m 0750 -o root -g tersewatch /etc/tersewatch
sudo install -m 0640 -o root -g tersewatch config.yaml /etc/tersewatch/config.yaml
sudo install -m 0600 deploy/tersewatch.env.example /etc/tersewatch/tersewatch.env   # 값 채우기
sudo install -d -m 0750 -o tersewatch -g tersewatch /var/lib/tersewatch
sudo install -m 0644 deploy/tersewatch.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now tersewatch
journalctl -u tersewatch -f
```

유닛은 전용 사용자, `NoNewPrivileges`, `ProtectSystem=strict`(쓰기는 `/var/lib/tersewatch`만), `ProtectHome`, `PrivateTmp`, `Restart=on-failure`를 씁니다. 감시할 로그·설정 파일은 읽기만 가능하면 되므로 tersewatch 사용자에게 읽기 권한을 주세요(예: `SupplementaryGroups=adm`). `/home` 아래 파일을 감시하면 `ProtectHome=read-only`로 바꿉니다.

| 파일 | 용도 |
| --- | --- |
| [`deploy/tersewatch.service`](deploy/tersewatch.service) | systemd 유닛 |
| [`deploy/tersewatch.env.example`](deploy/tersewatch.env.example) | 환경 변수 파일 템플릿(이름만) |
| [`deploy/mysql-readonly.sql`](deploy/mysql-readonly.sql) | MySQL/MariaDB 읽기 전용 계정 |
| [`deploy/redis-acl.txt`](deploy/redis-acl.txt) | Redis ACL 사용자 |
| [`deploy/docker-socket-proxy.compose.yml`](deploy/docker-socket-proxy.compose.yml) | GET-only Docker API 프록시 |
| [`deploy/deploy-mark.example.sh`](deploy/deploy-mark.example.sh) | 배포 스크립트용 `deploy-mark` 예시 |

### 데이터와 마이그레이션

- 데이터는 `data_dir/tersewatch.db`(SQLite WAL, `-wal`/`-shm` 파일 포함) 하나입니다. 백업은 서비스를 멈춘 뒤 세 파일을 함께 복사하거나 `sqlite3 tersewatch.db ".backup backup.db"`를 씁니다.
- rollup은 5분마다, retention은 1시간마다 실행됩니다. 시계가 앞으로 튀었다가 돌아오면(VM 스냅샷 복원, 부팅 시 NTP 보정, `date -s` 등) 다음 rollup이 `rollup watermark is in the future; clock moved backwards?` 오류를 한 번 남기고 진행 위치를 현재 시각으로 되돌린 뒤 빠진 구간을 다시 집계합니다. systemd 유닛은 `time-sync.target` 뒤에 시작해 이런 경우를 줄입니다.
- **DB 마이그레이션은 시작할 때 자동 실행**됩니다(최대 10분). 각 마이그레이션은 journal에 `storage: migration start`(버전, DB 크기, raw 행 수 추정, 필요한 여유 공간)와 `storage: migration done`(소요 시간)을 남기므로, 그 사이 로그가 멈춰 보여도 재시작하지 마세요. raw 메트릭 테이블을 다시 쓰는 마이그레이션(0004)은 측정상 **raw 1,000만 행에 약 22초**(SSD, 638 MiB DB; 클라우드 VM 디스크는 2~5배 예상)가 걸리고, 실행 중 **DB 크기만큼의 여유 디스크**가 필요합니다(측정: 파일 638→898 MiB, WAL 최대 262 MiB). 여유 공간이 부족하면 시작이 실패하고 롤백됩니다. 끝난 뒤 파일은 **VACUUM 없이는 줄어들지 않습니다**(빈 페이지는 이후 쓰기에 재사용). 공간을 돌려받으려면 서비스를 멈춘 상태에서 `sqlite3 /var/lib/tersewatch/tersewatch.db VACUUM`을 실행하세요(선택, DB 크기의 약 2배 여유 디스크 필요).
- 재시작 시 열려 있던 인시던트를 복원하고, 배포 마커는 `change_lookback` 범위 안에서 다시 읽습니다. 복원된 알림은 룰 엔진이 다시 발화해 확인할 때까지 기다리며, 대기 시간은 가장 긴 룰 `for` + 가장 느린 수집 주기 × 2 + 수집 타임아웃 + 1분(최소 10분)입니다(예: `for: 15m`, 기본 주기면 약 26분). 그 안에 다시 확인되지 않은 알림만 `TerseWatch 중단 중 복구되었거나…` 안내와 함께 종료하므로, 긴 `for` 룰이 발화 중일 때 재시작해도 거짓 복구나 인시던트 분리가 생기지 않습니다.

## 테스트

```bash
gofmt -l cmd internal                 # 비어 있어야 함 (make fmt-check)
go vet ./...
golangci-lint run                     # make lint
go test -race ./...                   # 단위 테스트, 네트워크·Docker 불필요 (make test)
go test -race -tags=integration ./... # testcontainers 통합 테스트, Docker 필요 (make test-integration)
TERSEWATCH_AI_EVAL=1 go test -tags=aieval ./internal/ai/...   # 실제 Claude API 정확도 평가, 비용 발생 (make ai-eval)
```

AI 평가 시나리오는 `internal/ai/testdata/eval/<시나리오>/`(`evidence.json` + `expected.yaml`)에 있으며 기본 `go test`와 CI에서는 실행되지 않습니다.

## 범위 밖 / 나중에

Slack·Discord 알림(`Notifier` 인터페이스로 추가 예정), Claude Code에서 쓰는 MCP 서버(코드 수준 원인 분석은 이 방식으로만), Prometheus `/metrics` 노출은 아직 없습니다.
