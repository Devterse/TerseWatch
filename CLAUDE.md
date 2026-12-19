# TerseWatch

## 프로젝트 목적
TerseWatch는 Go로 작성되는 단일 바이너리 기반 범용 모니터링 및 AI 장애 원인 분석 도구다. 감시 대상 서비스와 같은 서버에서 가볍게 실행되며, YAML 설정에 선언된 대상만 활성화해 수집·탐지·증거 보존·알림·AI 분석을 일관되게 처리한다.

**메신저 우선(Telegram-first)**: 웹 대시보드는 두지 않는다. 알림·AI 분석·후속 질의·헬스 리포트는 모두 Telegram 대화방에서 이뤄진다. 채널은 `Notifier` 인터페이스로 추상화해 Slack/Discord 웹훅을 나중에 추가할 수 있게 한다(SMS는 현재 범위 밖).

## 아키텍처 및 데이터 흐름
1. **설정 기반 활성화**: YAML 설정에 정의된 대상(`host`, `http`/Spring Actuator, `mysql`/MariaDB, `redis`, `docker`, `log`)만 수집기를 기동한다.
2. **의존성 그래프(`depends_on`)**: 대상 간 의존 관계를 선언해 하위 인프라(예: `main-db`) 장애 시 연쇄 알림을 `root cause: main-db / impact: terselog` 형태로 그룹핑한다.
3. **수집 파이프라인**: goroutine 기반 병렬 수집, 대상별 타임아웃, 메트릭 성격에 따른 계층적 수집 주기를 적용한다. 메트릭과 함께 **변경 이벤트(`ChangeEvent`)**도 수집한다: 컨테이너 재시작·이미지/태그 변경(docker), 프로세스·서비스 재시작(uptime 리셋: host 부팅 시각, MySQL `Uptime`, Redis `uptime_in_seconds`, Actuator `process.uptime`), 설정에 지정한 파일의 mtime 변경, 배포 마커(배포 스크립트가 버전/커밋을 기록).
4. **저장**: 순수 Go SQLite(`modernc.org/sqlite`)에 raw 메트릭을 저장하고 rollup 및 retention 정책으로 용량을 제한한다. retention은 **평소 값(baseline) 비교가 가능하도록** 기본값을 raw 48시간 / 5분 rollup 15일 / 1시간 rollup 90일로 둔다(5분 rollup은 "지난주 같은 시각" 비교에 7일+여유가 필요). 변경 이벤트는 30일, 인시던트 기록과 해결 메모(`Resolution`)는 유사 인시던트 검색을 위해 삭제하지 않고 보존한다(대용량 증거 원문만 90일 후 정리).
5. **룰 평가 및 증거 스냅샷**: `for` 지속 시간, 중복 억제(dedupe), 복구(recovery)를 평가한다. 인시던트 발생 시 휘발성 증거(lock waits, 실행 중 쿼리, 최근 에러 로그, 전후 메트릭 윈도우)를 incident ID로 즉시 스냅샷하고, 같은 시점에 **분석 컨텍스트**를 함께 고정 저장한다: 인시던트 직전 N시간(기본 6h)의 변경 이벤트, 핵심 메트릭의 평소 값(지난주 같은 시각·24시간 rolling 평균), 유사한 과거 인시던트와 해결 메모.
6. **2단계 알림(Telegram)**: 규칙 기반 1차 진단을 Telegram으로 즉시 발송한 뒤, Claude API 키가 설정된 경우에만 Anthropic Go SDK로 Claude API를 직접 호출한 AI 루트 원인 분석을 같은 메시지에 `editMessageText`로 덧붙인다. AI 분석에 MCP는 필요 없다. **API 키는 선택 설정이며, 키가 없으면 AI 기능 전체가 비활성화되고 규칙 기반 알림만으로 동작한다.** 1차 알림에는 AI 없이도 최근 변경 이벤트 요약, 평소 값 대비 수치, 유사 과거 인시던트(`#31과 비슷함 — 해결: …`)를 포함한다. AI 분석은 고정 구조(원인 / 확신도 / 근거 / 응급조치 / 근본 수정)로 출력하며 제공된 증거만 인용한다(아래 "AI 분석 품질 원칙").
7. **대화형 후속 조치**: 허용된 chat ID에서 온 봇 명령(`/status`, `/incident 42`·`#42 더 자세히`, `/resolve 42 <해결 메모>`, `/mute 30m`, `/unmute`)만 처리한다. `/resolve`로 남긴 해결 메모는 이후 유사 인시던트 알림과 AI 입력에 재사용된다.
8. **조기 경보·생존 감시**:
   - 매일 아침 헬스 리포트로 조기 경보(디스크 고갈 예측, 메모리 증가 추세, 커넥션 풀 대기, TTL 없는 Redis 키, 슬로우 쿼리 증가)를 Telegram으로 보낸다.
   - 외부 하트비트(예: Healthchecks.io)로 모니터링 대상 서버나 TerseWatch 자체의 다운을 감지한다.
9. **나중에(지금은 아님)**: 공식 MCP Go SDK 기반 MCP 서버(Claude 앱·Claude Code에서 인시던트·메트릭 심층 조회), Grafana 연동용 Prometheus `/metrics` 노출. **코드 수준 원인 분석은 이 MCP 서버를 애플리케이션 소스와 함께 Claude Code에서 쓰는 방식으로만 제공한다.** 내장 AI 분석은 소스 코드를 읽지 않는다.

## 엔드투엔드 흐름 (Flow)
1. **설치**: 단일 바이너리 + `config.yaml`(대상, `depends_on`, 임계치, Telegram 봇 토큰·허용 chat ID, 선택: mtime 감시 파일 목록·배포 마커 파일 경로). 봇 토큰은 환경 변수로 반드시 주입하고, Claude API 키(`ANTHROPIC_API_KEY`)는 **선택**이다(없으면 AI 비활성화). systemd 서비스로 실행한다.
2. **수집**: 생존 확인 10초 / 메트릭 15초 / 무거운 쿼리 5분 / 로그 tail로 신규 `ERROR` 감지. 변경 이벤트(컨테이너 재시작·이미지 변경, uptime 리셋, 설정 파일 mtime, 배포 마커)는 해당 수집 주기에 직전 값과 비교해 기록한다. 배포 스크립트는 `tersewatch deploy-mark --target terselog --version v1.4.2 --commit abc123`(배포 마커 파일에 한 줄 추가)로 배포를 알린다. SQLite에 저장하고 rollup + retention으로 용량을 제한한다.
3. **판정**: `for` 지속 시간을 갖는 룰로 장애를 확정하고, 추세 검사는 조기 경보로 흘려보낸다.
4. **그룹핑**: `depends_on`으로 연쇄 장애를 하나의 인시던트(root cause + impact)로 묶는다.
5. **증거 스냅샷**: 탐지 시점에 락, 실행 중 쿼리, 최근 에러 로그, 전후 ±10분 메트릭, Redis `INFO`를 인시던트 `#N`으로 저장한다. 함께 저장하는 분석 컨텍스트:
   - **최근 변경**: 인시던트 직전 6시간(설정 `incident.change_lookback`)의 관련 대상(root cause + impact) 변경 이벤트
   - **평소 값**: 인시던트를 일으킨 메트릭과 root cause 대상 핵심 메트릭의 현재 값 vs 지난주 같은 시각(5분 rollup, ±15분 평균) vs 24시간 rolling 평균(1시간 rollup)
   - **유사 과거 인시던트**: 같은 root cause 대상 + 같은 룰/신호 시그니처를 가진 과거 인시던트 최대 3건과 해결 메모(결정적 매칭, 임베딩 없음)
   - 각 증거 항목에는 인용용 ID(`E1`, `E2`, …)를 부여한다.
6. **즉시 알림**: 규칙 기반 1차 진단을 Telegram으로 약 1초 이내 발송한다. AI 없이도 최근 변경 요약(`2h 전 terselog 이미지 v1.4.1→v1.4.2`), 평소 값 대비 수치(`p95 1.8s, 평소 0.2s`), 유사 인시던트(`#31과 비슷함 — 해결: 커넥션 풀 20→40`)를 포함한다.
7. **AI 분석**: 수십 초 뒤 증거 요약·토큰 예산 내 축약 → PII/시크릿 마스킹 → Claude API(구조화 출력) → 파싱·인용 검증 → 같은 Telegram 메시지를 `editMessageText`로 수정해 `원인 / 확신도 / 근거 / 응급조치 / 근본 수정` 형식으로 덧붙인다. 구조화 출력 파싱에 실패하면 텍스트 응답을 그대로(길이 제한 적용) 덧붙인다. AI 호출은 rate limit을 걸며, AI가 없거나 실패해도 알림은 동작해야 한다. API 키가 없으면 이 단계를 건너뛰고 1차 알림을 그대로 둔다.
8. **대화형 후속**: `/status`(전체 대상 현재 상태), `#42 더 자세히` 또는 `/incident 42`(저장된 증거로 AI 재분석 후 답장. AI 비활성화 상태면 그 사실과 저장된 증거 요약만 답장), `/resolve 42 <해결 메모>`(해결 방법 기록, 여러 번 가능하며 최신 메모를 대표로 사용), `/mute 30m`·`/unmute`(일시 알림 음소거). 설정의 허용 chat ID 외 발신자는 무시한다.
9. **복구**: 지속 시간을 포함한 복구 메시지를 보내고 인시던트는 이력으로 보존한다. 해결 메모가 없으면 복구 메시지에 `/resolve 42 <메모>`로 해결 방법을 남기라는 안내를 붙인다.

추가로 매일 아침 헬스 리포트를 Telegram으로 보내고, 외부 하트비트로 서버/TerseWatch 전체 다운도 알린다.

## 예정 패키지 구조
```text
cmd/tersewatch/             # 진입점, DI 조립, 시그널 기반 graceful shutdown
internal/
  config/                   # YAML 설정 로딩, 스키마 검증, depends_on DAG 검증
  collector/
    host/                   # CPU, 메모리, 디스크, 네트워크 (gopsutil)
    http/                   # HTTP 상태 및 Spring Actuator 수집
    mysql/                  # MySQL/MariaDB 읽기 전용 상태·락·슬로우 쿼리 수집
    redis/                  # Redis 허용 명령 기반 상태·메모리·샘플링 수집
    docker/                 # Docker socket proxy(GET-only) 컨테이너 메트릭 + 재시작·이미지 변경 이벤트
    log/                    # 로그 파일 tail 및 에러 패턴 수집
    change/                 # 설정 파일 mtime 감시, 배포 마커 파일 tail (변경 이벤트 전용)
  storage/                  # modernc.org/sqlite 저장, rollup, retention, 변경 이벤트·해결 메모, baseline 조회
  rule/                     # 임계치/추세 룰 평가, for-duration, dedupe, recovery
  incident/                 # depends_on 루트 원인 그룹핑, 증거 스냅샷, 분석 컨텍스트(최근 변경·baseline·유사 인시던트) 조립
  notify/                   # Notifier 추상화, Telegram 알림·메시지 수정, 아침 헬스 리포트, 외부 하트비트
  bot/                      # Telegram 봇 명령(/status, /incident, /resolve, /mute, /unmute), chat ID allowlist
  ai/                       # PII 마스킹, rate limiter, 토큰 예산 축약, 구조화 출력 파싱·인용 검증, Anthropic Go SDK 원인 분석
    testdata/eval/          # AI 정확도 평가 fixture (기록된 증거 + 기대 원인)
  mcp/                      # (나중에, 선택) 공식 MCP Go SDK 기반 인시던트/메트릭 조회 서버
```

웹 대시보드(`internal/web`, html/template, htmx, go:embed UI)는 계획에서 제외한다.

`cmd/tersewatch`는 데몬 실행 외에 `deploy-mark` 서브커맨드를 둔다. 이 서브커맨드는 설정의 배포 마커 파일에 JSON 한 줄(`ts`, `target`, `version`, `commit`)을 추가할 뿐 네트워크 포트를 열지 않으며, 데몬의 `collector/change`가 이 파일을 tail해 변경 이벤트로 기록한다.

## 핵심 인터페이스
구현체는 아래 계약을 존중한다. 상세 시그니처 변경은 `architect`와 먼저 합의한다.

- `Collector`: 수집 대상별 공통 인터페이스 (`Name() string`, `Collect(ctx context.Context) (CollectResult, error)`). `CollectResult`는 메트릭과 함께 `Changes []ChangeEvent`를 담는다(변경 감지를 위한 별도 인터페이스는 두지 않는다).
- `Snapshotter`: 인시던트 발생 시 휘발성 진단 증거를 수집하는 선택적 인터페이스 (`Snapshot(ctx context.Context) (Evidence, error)`).
- `Notifier`: 알림 채널 추상화 (`Name() string`, `Send(ctx context.Context, msg AlertMessage) error`). 1차 구현은 Telegram이며, AI 분석 덧붙이기를 위한 메시지 수정(Telegram `editMessageText`)은 지원 채널에서만 쓰는 선택 기능으로 둔다(미지원 채널은 후속 메시지로 대체).
- `Store`: 메트릭·인시던트·스냅샷 영속화 인터페이스 (SQLite 구현과 테스트용 메모리/임시 DB 교체 가능). 추가 책임: 변경 이벤트 저장·기간 조회(`ChangesBetween`), rollup 기반 평소 값 조회(`Baseline`), 해결 메모 저장(`SaveResolution`), 시그니처 기반 유사 인시던트 조회(`SimilarIncidents`).
- `Analyzer`: AI 루트 원인 분석 인터페이스 (`Analyze(ctx context.Context, inc IncidentContext) (Analysis, error)` — 반드시 토큰 예산 축약·마스킹·rate limit 래퍼를 거친다). API 키가 없으면 `cmd/tersewatch`가 비활성 구현(호출 없이 "AI 비활성화" 결과 반환)을 주입해, 호출 측이 키 유무로 분기하지 않게 한다.

주요 도메인 타입(필드는 방향이며 세부는 `architect`가 확정):
- `ChangeEvent`: `Target`, `Kind`(`container_restart` | `image_change` | `process_restart` | `config_change` | `deploy`), `At`, `Detail`(예: 이전/새 이미지 태그, 버전·커밋, 파일 경로·mtime). 파일 **내용**은 읽거나 저장하지 않는다.
- `Baseline`: `Target`, `Metric`, `Current`, `LastWeek`(지난주 같은 시각 ±15분 평균, 데이터 부족 시 비어 있음), `Rolling24h`, `Unit`.
- `IncidentSignature`: root cause 대상 + 룰 이름(+ 신호 종류). 유사 인시던트 매칭 키.
- `Resolution`: `IncidentID`, `Note`, `At`, `ChatID`(허용 목록 내 발신자). 여러 개 가능, 최신을 대표로 사용.
- `SimilarIncident`: 과거 인시던트 ID·시각·지속 시간·대표 해결 메모·매칭 수준(시그니처 일치 / 대상만 일치).
- `EvidenceItem`: `ID`(`E1`…), `Kind`(metric, baseline, change, lock, query, log, redis_info, similar_incident 등), `Summary`(축약된 텍스트), `Priority`.
- `IncidentContext`: 인시던트 요약·`depends_on` 토폴로지 + `Evidence []EvidenceItem`(최근 변경, baseline, 유사 인시던트 포함).
- `Analysis`: `Cause`, `Confidence`(`high` | `medium` | `low` → 높음/중간/낮음), `Citations []Citation`(증거 ID + 그 증거가 뒷받침하는 내용), `Speculations []string`(추측으로 표시된 주장), `ImmediateActions []string`, `PermanentFixes []string`, `Insufficient bool` + `NextChecks []string`(판단 어려움일 때 추가로 볼 것), `Structured bool`(false면 파싱 실패로 `RawText`만 있음), `Disabled bool`.

## AI 분석 품질 원칙
- **증거 기반 분석**: AI 입력은 증거 스냅샷 + 최근 변경 + 평소 값 + 유사 과거 인시던트(해결 메모 포함)로 구성한다. "무엇이 바뀌었나", "평소와 얼마나 다른가", "예전에 어떻게 고쳤나"가 원인 판단의 1차 단서다.
- **고정 출력 구조**: `원인 / 확신도(높음·중간·낮음) / 근거 / 응급조치 / 근본 수정`. Anthropic tool use(강제 `tool_choice`)의 JSON 스키마로 받아 파싱하고 Telegram용으로 렌더링한다. 파싱 실패 시 텍스트 응답을 길이 제한 내에서 그대로 붙이고 "구조화 실패" 표시를 단다.
- **인용 규칙**: 프롬프트는 (1) 제공된 증거 ID만 인용, (2) 증거로 뒷받침되지 않는 주장은 `추측`으로 표시, (3) 증거가 부족하면 원인을 지어내지 말고 `판단 어려움` + 추가로 확인할 것을 답하도록 요구한다. 응답의 인용 ID가 입력에 없으면 해당 인용을 버리고, 유효 인용이 하나도 없으면 확신도를 `낮음`으로 내린다.
- **토큰 예산**: 입력은 설정 가능한 상한(기본 약 8k 토큰, 출력 약 1k 토큰) 안에서 우선순위로 축약한다: 룰 발화 내용·토폴로지 > 최근 변경 > baseline > 유사 인시던트 > 락·실행 중 쿼리 > 에러 로그(템플릿별 중복 제거 후 상위 N개). 축약은 마스킹 이전에 하되, 축약 결과 전체가 마스킹을 통과한 뒤에만 전송한다.
- **분석 범위**: 내장 AI 분석은 **인프라·설정 수준 원인**(리소스 고갈, 락 경합, 커넥션 풀, eviction, 디스크, 배포·재시작·설정 변경 시점과의 상관관계)을 다룬다. 애플리케이션 소스 코드를 읽지 않으므로 코드 수정안을 제시하지 않는다. 코드 문제가 의심되면 "애플리케이션 코드 확인 필요(관련 변경: 배포 v1.4.2)"처럼 범위만 짚는다. 응급조치·근본 수정도 인프라·설정·운영 조치(롤백, 풀 크기, `maxmemory-policy`, 인덱스 검토 요청, 디스크 정리 등)로 한정한다. 코드 수준 분석은 나중에 MCP 서버를 Claude Code에서 소스와 함께 쓰는 방식으로 제공한다.
- **AI 없이도 유용**: 최근 변경·baseline·유사 인시던트는 규칙 기반 1차 알림과 `/incident` 답장에도 그대로 쓴다. AI는 이를 해석할 뿐 수집하지 않는다.
- **정확도 평가**: 원인을 아는 장애 시나리오의 기록된 증거 fixture로 "올바른 root cause를 지목하는가"를 반복 검증한다(아래 테스트 규칙).

## 기술 스택
- **언어/런타임**: Go (단일 바이너리, CGO 없이 빌드 가능한 구성 지향)
- **수집/클라이언트**: `gopsutil`, `database/sql` + 드라이버, `go-redis`, Docker Go SDK, `net/http`, `yaml.v3`
- **저장/AI/메신저**: `modernc.org/sqlite`, Anthropic Go SDK, Telegram Bot API(`net/http` 직접 호출, 별도 SDK 없음)
- **나중에(선택)**: 공식 MCP Go SDK, Prometheus `/metrics` 노출
- **테스트/검증**: `testcontainers-go`, `Toxiproxy`, `k6`, `go vet`, `golangci-lint`, `go test -race`

## 안전 규칙 (Hard Rules — 절대 위반 금지)
모니터링 도구가 감시 대상 서비스에 장애를 유발해서는 안 된다.
- **읽기 전용 보장**: DB와 Redis는 읽기 전용 계정을 전제로 하며 상태 변경 쿼리/명령을 절대 실행하지 않는다.
- **커넥션 풀 제한**: 대상 DB/Redis 커넥션 풀 최대 크기는 `1~2`로 엄격히 제한한다.
- **저비용 조회만 허용**: 풀 테이블 스캔, `KEYS *`, 무거운 전체 스키마 스캔 등 부하가 큰 조회를 금지한다.
- **Redis 명령 Allowlist**: 허용 목록에 등록된 안전한 읽기 명령(`INFO`, `DBSIZE`, `SLOWLOG GET`, 소량 `SCAN` 등)만 실행한다.
- **Docker GET-only**: Docker API는 반드시 socket proxy를 통한 `GET` 요청만 허용하며 컨테이너 제어·쓰기 권한을 사용하지 않는다.
- **PII/시크릿 마스킹 필수**: 외부 AI로 전송되는 모든 로그·쿼리·메타데이터(변경 이벤트 상세, 배포 마커, `/resolve` 해결 메모, 유사 인시던트 요약 포함)는 전송 직전 마스킹 파이프라인을 반드시 통과해야 한다(우회 경로 금지).
- **AI 호출 상한**: AI 분석 호출에 rate limit, 동시성 제한, 타임아웃을 강제해 장애 폭주 시 비용·지연 폭증을 막는다.
- **장애 격리**: 개별 수집기나 AI 호출의 실패·타임아웃이 다른 수집기나 규칙 기반 1차 알림을 중단시켜서는 안 된다.
- **봇 접근 제어**: Telegram 봇 명령(쓰기 성격인 `/resolve` 포함)은 설정의 허용 chat ID에서 온 것만 처리하고 그 외는 조용히 무시한다. 봇 토큰·API 키는 환경 변수로만 받고 로그·에러 메시지·AI 입력에 절대 남기지 않는다(봇 API URL에 토큰이 포함되므로 URL 로깅 주의).
- **리소스 목표**: 상시 운영 시 메모리 `< 50MB`, CPU `~1%` 이내를 유지한다.

## 코딩 규칙
- 모든 Go 파일은 `gofmt`를 통과해야 한다.
- 패키지는 작고 단일 책임을 갖게 유지한다.
- 모든 네트워크·DB·파일·외부 호출에 `context.Context`와 명시적 타임아웃을 전달한다.
- 전역 가변 상태(global mutable state)를 두지 않는다. 의존성은 생성자로 주입한다.
- 외부 의존성은 최소화한다. 확정 스택 외 라이브러리 추가 시 근거를 남긴다.
- 에러는 문맥과 함께 래핑(`fmt.Errorf("...: %w", err)`)하고 조용히 무시하지 않는다.

## 테스트 규칙
- 새 기능이나 버그 수정에는 반드시 단위 테스트를 함께 작성한다.
- 수집기(`internal/collector/*`)는 `testcontainers-go` 기반 통합 테스트로 실제 대상 동작과 읽기 전용 제약을 검증한다.
- 장애 탐지·그룹핑·알림 파이프라인은 `Toxiproxy`와 `k6` 기반 장애 주입 시나리오로 실제 알림 발화와 복구까지 증명한다.
- **AI 정확도 평가**: 원인이 알려진 장애 시나리오(Redis `maxmemory`/eviction, DB 락 경합, 커넥션 풀 고갈, 디스크 고갈, 에러 직전 잘못된 배포, 증거 부족 케이스)를 장애 주입으로 재현해 증거를 기록하고, `internal/ai/testdata/eval/<시나리오>/`에 `evidence.json`(마스킹된 `IncidentContext`) + `expected.yaml`(기대 root cause 대상·원인 범주·반드시 인용할 증거 ID·허용 확신도)로 보관한다.
  - 기본 `go test`: 가짜 Analyzer/가짜 Anthropic 서버로 프롬프트 조립(변경·baseline·유사 인시던트 포함), 토큰 예산 축약, 구조화 출력 파싱·인용 검증, 파싱 실패 fallback, Telegram 렌더링을 검증한다. 네트워크 호출 없음.
  - 실제 API 평가: `//go:build aieval` 태그 + `TERSEWATCH_AI_EVAL=1` + `ANTHROPIC_API_KEY`가 모두 있을 때만 실행하고 시나리오별 적중 여부를 표로 보고한다. 기본 `go test`·CI에서는 절대 실행하지 않는다.
- 모든 테스트는 `-race` 플래그로 데이터 레이스가 없어야 한다.

## 빌드 · 테스트 · 린트
> 현재 설계 단계로 Go 모듈 초기화 후 아래 명령을 표준으로 사용한다.

```bash
# 포맷팅
gofmt -w .

# 정적 분석 및 린트
go vet ./...
golangci-lint run

# 단위 테스트 (레이스 감지기 포함)
go test -race ./...

# 통합 테스트 (testcontainers 등)
go test -race -tags=integration ./...

# AI 정확도 평가 (실제 Claude API 호출, 수동·선택 실행)
TERSEWATCH_AI_EVAL=1 go test -tags=aieval ./internal/ai/...

# 단일 바이너리 빌드
go build -o bin/tersewatch ./cmd/tersewatch
```

## 에이전트 팀 활용 가이드
`.claude/agents/`에 6개 역할별 서브에이전트가 정의되어 있다. 메인 세션은 직접 모든 작업을 처리하기보다 성격에 맞는 에이전트에 위임해 품질과 안전 규칙을 유지한다.

| 에이전트 | 담당 영역 | 위임 시점 |
| --- | --- | --- |
| `architect` | 패키지 구조, 인터페이스, YAML 스키마, 작업 분할, `CLAUDE.md` | 새 기능 설계, 패키지 경계/인터페이스 변경, 큰 작업 분해 |
| `collector-dev` | `internal/collector/{host,http,mysql,redis,docker,log,change}` | 수집기 구현·버그 수정·쿼리/메모리 최적화, 변경 이벤트(재시작·이미지 변경·uptime 리셋·설정 mtime·배포 마커) 감지 |
| `alert-dev` | `internal/storage`, `rule`, `incident`, `notify`, `bot` | 룰 평가, `depends_on` 그룹핑, 스냅샷, 변경 이벤트 저장, rollup 기반 baseline, 유사 인시던트 매칭, `/resolve`, Telegram 알림·메시지 수정·봇 명령·mute, 헬스 리포트, 하트비트 |
| `ai-dev` | `internal/ai`, (나중에) `internal/mcp` | Claude API 직접 호출 루트 원인 분석(자동·명령 요청), 구조화 출력·인용 검증, 토큰 예산, PII 마스킹, rate limit, (선택) MCP 도구 |
| `test-engineer` | 단위·통합 테스트, `testcontainers-go`, `Toxiproxy`/`k6`, `httptest` 가짜 Telegram, AI 평가 fixture | 테스트 보강, 장애 주입 시나리오 작성 및 알림 발화 검증, AI 정확도 평가 시나리오 |
| `reviewer` | 읽기 전용 코드 리뷰(파일 수정 금지) | 구현 완료 후 PR/커밋 전 안전 규칙·리소스·에러 처리·커버리지·AI 인용/fallback·`/resolve` 접근 제어 점검 |

`internal/config`, `cmd/tersewatch` 조립 작업은 `architect`가 경계와 스키마를 확정한 뒤 메인 세션에서 직접 진행하거나 범위가 큰 부분만 관련 에이전트에 위임한다.

### 권장 작업 흐름
1. **설계**: 새 마일스톤이나 인터페이스 변경은 `architect`로 스펙·인터페이스·작업 목록을 확정한다.
2. **병렬 구현**: 인터페이스가 확정되면 영역별로 `collector-dev`, `alert-dev`, `ai-dev`에 작업을 분배한다.
3. **검증**: `test-engineer`로 통합 테스트 및 장애 주입 시나리오를 추가하고 `go test -race` 통과를 확인한다.
4. **리뷰**: 커밋 전 반드시 `reviewer`를 호출해 안전 규칙(읽기 전용, 마스킹, 리소스)과 코드 품질을 점검한다. 지적 사항 수정 후 커밋한다.
