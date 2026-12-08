# 제어 비용·관측 판정·배치 적용 후속 해결 계획

## 남은 실수용

전체 control round와 Tick wall time, 정상 정리 뒤 물리 전환, executor 교대 뒤 공식 품질을 각각 확인한다. 수치 계산의 경량화나 로컬 회귀 통과로 실클러스터 수용을 대신하지 않는다.

비교 근거는 `036e00a54442b085121f6fc7464b9c37042d8e74`, Helm230의 control373 E5 두 stage다. 원문은 `/home/genesis1/.cache/chill-assets/ops/pools-deploy/deployB/control-373-request-control-interference-20261110/`의 `final-report.md`, `complete-native-control-cost.json`, `cpu-during-e5.pb.gz`, `observation-quality-blockers.json`에 있다. 이 실행은 offered 78,486건이 모두 기한 내 완료됐으나, 부하창 88개 decision 중 87개의 capture+evaluation이 10초를 넘었다. 세 executor의 열린 영향 구간 때문에 공식 품질은 미평가였다.

## 운영 준비

정상 공급을 유지하며 기존 unroute/drain/remove와 대체 준비로 대상 executor를 교대한다. 정확한 Pod/container 종료, 영향 구간의 유한 종료 시각, 새 공급 Ready와 route를 확인한 뒤 측정창을 연다. actor-empty CLEAR는 과거 영향 종료의 근거가 아니다. [관측 설계](observability-split.md#crash와-종료)의 계약을 따른다.

종료가 확인된 Pod-only 재고는 [구현 설계](scheduler-implementation.md#실물-장부)의 정상 remove 경로를 사용한다. 수동 Pod 삭제로 배치 전환 결과를 대신하지 않는다. 실제 양의 목적지는 `target.routing[workloadUID][instanceID] > 0`으로 판별하며 비라우팅 재고를 선택된 목적지로 세지 않는다.

최초 unclean predecessor의 발생 원인은 보존된 run 파일이 없어 확정하지 못했다. 기존 raw와 published 결과는 유지한다.

## 비용과 실행 결과 수집

control373과 같은 두 정책의 E5를 실행하고 정확한 source, 설정, 교대한 executor·하드웨어·profile·공급 조건을 보존한다. round↔Tick은 `control.tickAt`, Tick↔decision은 `control.decisionAt`으로 연결한다. `filter=all`로 오류, Keep, fallback과 중도 반환도 분모에 넣는다. 시간 경계는 [스케줄러 API](scheduler-api.md#제어-시간과-탐색-진단)를 따른다.

| 수용 항목 | 확인 기준 |
|---|---|
| 요청·SLO | offered 전체의 on-time/late/error/timeout과 설정된 분위수. 기준 실행의 100%를 새 SLO 규칙으로 강제하지 않음 |
| 제어 비용 | 전체 round와 Tick, 단계별 시간, ControlInterval 초과 횟수·최대값. 대표 입력과 실부하에서 10초 이내 여부 확인; 지속 초과면 성능 수용 보류 |
| 공식 품질 | 구간에 실제 적용되는 근거로 판정. 정당한 불확실성은 미평가로 유지 |
| 적용·동결 | 선택→적용 결과→신규 접수/native 연결. 기존 요청의 POST·신원 동결 유지 |
| 기록·자원 | assigned/final·native·archive 연결, 정상 drain/cleanup, heap·working set·GC·queue·재시작 확인 |
| 비교 범위 | 같은 cohort와 에너지 범위 사용. 계산 비용·배치·executor 교대에 따른 차이를 구분 |

CPU·heap은 같은 stage 상대 시점, 표본 길이와 GC 조건으로 비교한다. historical scheduler 조회 비용은 제어 Tick과 별도로 분류한다. 완료 행 자신의 기록 제출, 비동기 영속과 물리 완료를 elapsed에 섞지 않는다.

요청 경로 개선, 제어 주기 충족, 공식 평가 가능 여부와 실제 배치 적용을 각각 판정한다. 전체 풀 에너지와 전환 예측의 수용은 [실클러스터 수용 기준](scheduler-operations.md#실클러스터-수용-기준)을 따른다.

## 비용이 남을 때의 조사

전체 시간 분해에서 남은 지배 비용을 확인한 뒤에만 catalog의 mutable 반환 복사, actual-keep 구성의 반복 계산 또는 capture 조회를 줄인다. 필수 실물·owner·관측 사실과 기존 memo 수명은 유지한다. 조건부 service 계산은 [실행기 계약](scheduler-runtime-measurement.md#실제-s와-g의-조건부-법칙)을 따른다.

의미 보존 최적화 뒤에도 제어 주기를 지속 초과하면 남은 비용과 선택 품질의 교환관계를 제시한다. 탐색 범위·예산·근사·제어 주기 변경은 그 근거로 결정한다.
