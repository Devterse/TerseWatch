# TerseWatch

## 프로젝트 목적
TerseWatch는 Go로 작성되는 단일 바이너리 기반 범용 모니터링 및 AI 장애 원인 분석 도구다. 감시 대상 서비스와 같은 서버에서 가볍게 실행되며, YAML 설정에 선언된 대상만 활성화해 수집·탐지·증거 보존·알림·AI 분석·MCP 조회를 일관되게 처리한다.

## 아키텍처 및 데이터 흐름
1. **설정 기반 활성화**: YAML 설정에 정의된 대상(`host`, `http`/Spring Actuator, `mysql`/MariaDB, `redis`, `docker`, `log`)만 수집기를 기동한다.
2. **의존성 그래프(`depends_on`)**: 대상 간 의존 관계를 선언해 하위 인프라(예: `main-db`) 장애 시 연쇄 알림을 `root cause: main-db / impact: terselog` 형태로 그룹핑한다.
3. **수집 파이프라인**: goroutine 기반 병렬 수집, 대상별 타임아웃, 메트릭 성격에 따른 계층적 수집 주기를 적용한다.
4. **저장**: 순수 Go SQLite(`modernc.org/sqlite`)에 raw 메트릭을 저장하고 rollup 및 retention 정책으로 용량을 제한한다.
5. **룰 평가 및 증거 스냅샷**: `for` 지속 시간, 중복 억제(dedupe), 복구(recovery)를 평가한다. 인시던트 발생 시 휘발성 증거(lock waits, 실행 중 쿼리, 최근 에러 로그, 전후 메트릭 윈도우)를 incident ID로 즉시 스냅샷한다.
6. **2단계 알림**: 규칙 기반 1차 진단을 Slack/Discord로 즉시 발송한 뒤, Anthropic Go SDK로 수행한 AI 루트 원인 분석을 후속 첨부한다.
7. **사후 조회·조기 경보·생존 감시**:
   - 공식 MCP Go SDK 기반 MCP 서버로 Claude가 인시던트·메트릭을 조회한다.
   - 매일 아침 헬스 리포트로 조기 경보(디스크 고갈 예측, 메모리 증가 추세, 커넥션 풀 대기, TTL 없는 Redis 키, 슬로우 쿼리 증가)를 제공한다.
   - 외부 하트비트(예: Healthchecks.io)로 모니터링 대상 서버 전체 다운을 감지한다.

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
    docker/                 # Docker socket proxy(GET-only) 컨테이너 메트릭 수집
    log/                    # 로그 파일 tail 및 에러 패턴 수집
  storage/                  # modernc.org/sqlite 저장, rollup, retention
  rule/                     # 임계치/추세 룰 평가, for-duration, dedupe, recovery
  incident/                 # depends_on 루트 원인 그룹핑, 일시적 증거 스냅샷 관리
  notify/                   # Slack/Discord 알림, 아침 헬스 리포트, 외부 하트비트
  ai/                       # PII 마스킹, rate limiter, Anthropic Go SDK 원인 분석
  mcp/                      # 공식 MCP Go SDK 기반 인시던트/메트릭 조회 서버
  web/                      # html/template + htmx + go:embed 경량 대시보드
```

## 핵심 인터페이스
구현체는 아래 계약을 존중한다. 상세 시그니처 변경은 `architect`와 먼저 합의한다.

- `Collector`: 수집 대상별 공통 인터페이스 (`Name() string`, `Collect(ctx context.Context) (CollectResult, error)`).
- `Snapshotter`: 인시던트 발생 시 휘발성 진단 증거를 수집하는 선택적 인터페이스 (`Snapshot(ctx context.Context) (Evidence, error)`).
- `Notifier`: 알림 채널 추상화 (`Name() string`, `Send(ctx context.Context, msg AlertMessage) error`).
- `Store`: 메트릭·인시던트·스냅샷 영속화 인터페이스 (SQLite 구현과 테스트용 메모리/임시 DB 교체 가능).
- `Analyzer`: AI 루트 원인 분석 인터페이스 (`Analyze(ctx context.Context, inc IncidentContext) (Analysis, error)` — 반드시 마스킹·rate limit 래퍼를 거친다).

## 기술 스택
- **언어/런타임**: Go (단일 바이너리, CGO 없이 빌드 가능한 구성 지향)
- **수집/클라이언트**: `gopsutil`, `database/sql` + 드라이버, `go-redis`, Docker Go SDK, `net/http`, `yaml.v3`
- **저장/AI/MCP/웹**: `modernc.org/sqlite`, Anthropic Go SDK, 공식 MCP Go SDK, `html/template` + `htmx` + `go:embed`
- **테스트/검증**: `testcontainers-go`, `Toxiproxy`, `k6`, `go vet`, `golangci-lint`, `go test -race`

## 안전 규칙 (Hard Rules — 절대 위반 금지)
모니터링 도구가 감시 대상 서비스에 장애를 유발해서는 안 된다.
- **읽기 전용 보장**: DB와 Redis는 읽기 전용 계정을 전제로 하며 상태 변경 쿼리/명령을 절대 실행하지 않는다.
- **커넥션 풀 제한**: 대상 DB/Redis 커넥션 풀 최대 크기는 `1~2`로 엄격히 제한한다.
- **저비용 조회만 허용**: 풀 테이블 스캔, `KEYS *`, 무거운 전체 스키마 스캔 등 부하가 큰 조회를 금지한다.
- **Redis 명령 Allowlist**: 허용 목록에 등록된 안전한 읽기 명령(`INFO`, `DBSIZE`, `SLOWLOG GET`, 소량 `SCAN` 등)만 실행한다.
- **Docker GET-only**: Docker API는 반드시 socket proxy를 통한 `GET` 요청만 허용하며 컨테이너 제어·쓰기 권한을 사용하지 않는다.
- **PII/시크릿 마스킹 필수**: 외부 AI로 전송되는 모든 로그·쿼리·메타데이터는 전송 직전 마스킹 파이프라인을 반드시 통과해야 한다(우회 경로 금지).
- **AI 호출 상한**: AI 분석 호출에 rate limit, 동시성 제한, 타임아웃을 강제해 장애 폭주 시 비용·지연 폭증을 막는다.
- **장애 격리**: 개별 수집기나 AI 호출의 실패·타임아웃이 다른 수집기나 규칙 기반 1차 알림을 중단시켜서는 안 된다.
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

# 단일 바이너리 빌드
go build -o bin/tersewatch ./cmd/tersewatch
```

## 에이전트 팀 활용 가이드
`.claude/agents/`에 6개 역할별 서브에이전트가 정의되어 있다. 메인 세션은 직접 모든 작업을 처리하기보다 성격에 맞는 에이전트에 위임해 품질과 안전 규칙을 유지한다.

| 에이전트 | 담당 영역 | 위임 시점 |
| --- | --- | --- |
| `architect` | 패키지 구조, 인터페이스, YAML 스키마, 작업 분할, `CLAUDE.md` | 새 기능 설계, 패키지 경계/인터페이스 변경, 큰 작업 분해 |
| `collector-dev` | `internal/collector/{host,http,mysql,redis,docker,log}` | 수집기 구현·버그 수정·쿼리/메모리 최적화 |
| `alert-dev` | `internal/storage`, `rule`, `incident`, `notify` | 룰 평가, `depends_on` 그룹핑, 스냅샷, 알림, 헬스 리포트, 하트비트 |
| `ai-dev` | `internal/ai`, `internal/mcp` | AI 루트 원인 분석, PII 마스킹, rate limit, MCP 도구 구현 |
| `test-engineer` | 단위·통합 테스트, `testcontainers-go`, `Toxiproxy`/`k6` | 테스트 보강, 장애 주입 시나리오 작성 및 알림 발화 검증 |
| `reviewer` | 읽기 전용 코드 리뷰(파일 수정 금지) | 구현 완료 후 PR/커밋 전 안전 규칙·리소스·에러 처리·커버리지 점검 |

`internal/config`, `internal/web`, `cmd/tersewatch` 조립 작업은 `architect`가 경계와 스키마를 확정한 뒤 메인 세션에서 직접 진행하거나 범위가 큰 부분만 관련 에이전트에 위임한다.

### 권장 작업 흐름
1. **설계**: 새 마일스톤이나 인터페이스 변경은 `architect`로 스펙·인터페이스·작업 목록을 확정한다.
2. **병렬 구현**: 인터페이스가 확정되면 영역별로 `collector-dev`, `alert-dev`, `ai-dev`에 작업을 분배한다.
3. **검증**: `test-engineer`로 통합 테스트 및 장애 주입 시나리오를 추가하고 `go test -race` 통과를 확인한다.
4. **리뷰**: 커밋 전 반드시 `reviewer`를 호출해 안전 규칙(읽기 전용, 마스킹, 리소스)과 코드 품질을 점검한다. 지적 사항 수정 후 커밋한다.
