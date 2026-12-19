# TerseWatch

TerseWatch는 감시 대상 서비스와 같은 서버에 단일 바이너리로 배포되어 동작하는 Go 기반 범용 모니터링 및 AI 장애 원인 분석 도구입니다. YAML 설정에 선언된 대상(호스트, HTTP/Spring Actuator, MySQL/MariaDB, Redis, Docker, 로그)만 저부하·읽기 전용으로 수집하고, `depends_on` 의존성 기반 루트 원인 그룹핑과 휘발성 증거 스냅샷, Telegram 즉시 알림, PII 마스킹을 거친 AI 원인 분석(같은 메시지에 덧붙임), Telegram 봇 명령(`/status`, `/incident 42`, `/mute 30m`), 아침 헬스 리포트, 외부 하트비트 기능을 제공합니다.

웹 대시보드 없이 메신저(Telegram) 중심으로 동작합니다. Slack/Discord 웹훅은 공통 `Notifier` 인터페이스로 나중에 추가할 수 있으며, Claude 앱용 MCP 서버와 Grafana용 Prometheus `/metrics` 노출은 이후 선택 기능입니다.

**현재 상태:** 설계 단계
