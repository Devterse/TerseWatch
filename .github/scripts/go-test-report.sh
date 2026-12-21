#!/usr/bin/env bash
# go test -json 결과를 사람이 읽을 수 있게 정리한다.
#   - 실패한 테스트·패키지·빌드 오류의 출력만 로그에 다시 찍는다(-json 로그는 읽기 어렵다).
#   - 통과·실패·skip 수를 GitHub Step Summary 표로 남긴다(서브테스트 포함).
# 사용법: go-test-report.sh <go test -json 파일> <요약 제목>
set -euo pipefail

json="$1"
title="$2"
summary="${GITHUB_STEP_SUMMARY:-/dev/stdout}"

if [ ! -s "$json" ]; then
  echo "### ${title}: 결과 없음(테스트 전에 실패)" >> "$summary"
  exit 0
fi

count() { jq -r --arg a "$1" 'select(.Test != null and .Action == $a) | .Action' "$json" | wc -l | tr -d ' '; }
pass="$(count pass)"
fail="$(count fail)"
skip="$(count skip)"
failed_pkgs="$(jq -r 'select(.Test == null and .Action == "fail") | .Package' "$json" | sort -u)"
# build-fail의 ImportPath는 "pkg [pkg.test]" 형태라 대괄호 부분을 떼어 낸다
build_errs="$(jq -r 'select(.Action == "build-fail") | .ImportPath | sub(" \\[.*\\]$"; "")' "$json" | sort -u)"

{
  echo "### ${title}"
  echo "| 통과 | 실패 | skip |"
  echo "|---|---|---|"
  echo "| ${pass} | ${fail} | ${skip} |"
  if [ -n "$failed_pkgs" ] || [ -n "$build_errs" ]; then
    echo
    echo "실패한 패키지:"
    printf '%s\n' $failed_pkgs $build_errs | sort -u | sed 's/^/- `/; s/$/`/'
  fi
} >> "$summary"

# 실패한 테스트와 테스트 밖에서 실패한 패키지(빌드 오류, TestMain, 타임아웃)의 출력만 보여 준다.
if [ "$fail" != "0" ] || [ -n "$failed_pkgs" ] || [ -n "$build_errs" ]; then
  echo "::group::실패 출력"
  jq -js '
    (map(select(.Action == "fail" and .Test != null) | {key: "\(.Package)|\(.Test)", value: true}) | from_entries) as $ft
    | (map(select(.Action == "fail" and .Test == null) | {key: .Package, value: true}) | from_entries) as $fp
    | .[]
    | select(
        (.Action == "build-output")
        or (.Action == "output" and .Test != null and $ft["\(.Package)|\(.Test)"])
        or (.Action == "output" and .Test == null and $fp[.Package])
      )
    | .Output // empty
  ' "$json"
  echo "::endgroup::"
fi
