# TerseWatch

TerseWatch는 감시 대상 서비스와 같은 서버에 단일 바이너리로 배포되어 동작하는 Go 기반 범용 모니터링 및 AI 장애 원인 분석 도구입니다. YAML 설정에 선언된 대상(호스트, HTTP/Spring Actuator, MySQL/MariaDB, Redis, Docker, 로그)만 저부하·읽기 전용으로 수집하고, `depends_on` 의존성 기반 루트 원인 그룹핑과 휘발성 증거 스냅샷, Slack/Discord 즉시 알림, PII 마스킹을 거친 AI 원인 분석, 아침 헬스 리포트, MCP 사후 조회 기능을 제공합니다.

**현재 상태:** 설계 단계
