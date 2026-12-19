# TerseWatch

TerseWatch는 감시 대상 서비스와 같은 서버에 단일 바이너리로 배포되어 동작하는 Go 기반 범용 모니터링 및 AI 장애 원인 분석 도구입니다. YAML 설정에 선언된 대상(호스트, HTTP/Spring Actuator, MySQL/MariaDB, Redis, Docker, 로그)만 저부하·읽기 전용으로 수집하고, `depends_on` 의존성 기반 루트 원인 그룹핑과 휘발성 증거 스냅샷, Telegram 즉시 알림, PII 마스킹을 거친 AI 원인 분석(같은 메시지에 덧붙임), Telegram 봇 명령(`/status`, `/incident 42`, `/mute 30m`), 아침 헬스 리포트, 외부 하트비트 기능을 제공합니다.

AI 분석은 선택 기능입니다. Claude API 키(`ANTHROPIC_API_KEY`)를 설정하면 켜지고, 키가 없으면 AI 없이 규칙 기반 알림만으로 동작합니다. 알림과 AI 분석에는 최근 변경 이력(배포·재시작·설정 변경), 평소 값 대비 수치, `/resolve`로 기록한 유사 과거 인시던트의 해결 방법이 함께 들어가며, AI는 인프라·설정 수준 원인을 증거 인용과 확신도와 함께 답합니다(애플리케이션 소스 코드는 읽지 않습니다).

웹 대시보드 없이 메신저(Telegram) 중심으로 동작합니다. Slack/Discord 웹훅은 공통 `Notifier` 인터페이스로 나중에 추가할 수 있으며, Claude 앱용 MCP 서버와 Grafana용 Prometheus `/metrics` 노출은 이후 선택 기능입니다.

**현재 상태:** 설계 단계
