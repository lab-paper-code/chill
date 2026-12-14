# Scheduler 설정과 관측 API

설정 수락, 권한과 조회 projection의 계약이다. 판단과 전환은 [구현 설계](scheduler-implementation.md), 수치 모델은 [계획기](analytic-planner.md), 요청 접수는 [워크로드 관리](workload-management.md), 저장과 원시 조회는 [관측 설계](observability-split.md)를 따른다.

## 구성 입력

`--serving-scheduler-configmap`과 `--serving-scheduler-config-key`로 Serving namespace의 구성을 읽는다. 기본 key는 `scheduler.json`이다. ConfigMap 이름이 비면 자동제어 없이 관리와 추론을 실행한다.

설정은 strict JSON이다. CPU 상한, quota나 mask 같은 미선언 입력은 거절한다. duration 필드는 정수 ns이며 생략과 명시0을 필드별 검증 규칙으로 구분한다.

| 필드 | 의미 |
|---|---|
| `settings.observationWindowNanos` | 부하와 피드백 관측창, 양수. 워크로드의 부하 창은 이 창 안에서 도착률 변화를 감지한 시각에서 다시 시작한다 |
| `settings.controlIntervalNanos` | 제어 주기, 양수. 변화 감지 검정의 경계 간격 |
| `settings.comparisonPeriodNanos` | 모든 후보와 keep의 고정 에너지 기간, 양수 |
| `settings.maxReplicas`, `maxInstances` | UID별 복제와 전체 실물 및 미생성 예약 상한 |
| `settings.servingMemoryBytes` | frozen memory envelope 안 queue headroom의 상한 |
| `settings.completionMarginMS` | 필수 유한 비음수. 유효 TOTAL/POST 표본이 없을 때 초기값 |
| `settings.capacityMinimumRequests`, `capacityGridSteps`, `capacityBisectionWidth`, `capacityTailSamples` | 명시 offline 전체 rate 탐색 설정. 최소 요청 수, grid와 tail은 양수, width는 유한 `(0,1]`. 창 길이, 창 수와 충족창 수는 offline 도구의 입력이다 |
| `settings.controls` | placement, resources, replicas, routing, batching, power, membership |
| `settings.autonomousWorkloads` | 현재 UID 중 자동제어 대상. PUT에서 미등록 UID 제거 |
| `settings.excludedNodes` | 중복과 빈 이름 없는 Node 이름. keep과 실물 점유 유지 |
| `settings.sloPriorityStrategy` | `excess` 기본 또는 `workload` |
| `settings.workloadPriority` | 중복과 빈 값 없는 UID 순서. 미등록 UID 보존, 평가에서는 무시 |
| `settings.transitionReserveFraction`, `scaleDownHeadroomFraction` | 전환 실제 예비와 최종 하강 수요 여유 |
| `settings.defaultDispatchOccupancyNanos` | 모든 batch의 명시 scalar fallback |
| `settings.defaultOperationCost` | prepare/remove/power의 명시 seconds와 whole-wall joules 추정 |
| `settings.defaultIdlePower` | 명시 nodeWatts와 perInstanceWatts 추정 |
| `settings.planSearchStrategy` | `v1` 또는 기본 `v2` |
| `settings.planSearchWorkers` | 양수. 이웃 탐색과 정밀 funnel의 병렬 수 |
| `settings.planSearchEvaluations` | 증분 탐색 평가 수, 기본500000 |
| `settings.planExactFinalists`, `planPolishActive` | 기본16과8. active0은 전체 변형 |
| `settings.planPostFilterFinalists`, `planPricedStart` | 기본false와true |
| `reserved` | Node별 memoryBytes와 GPUUUID 예약. CPU 예약 없음 |
| `powerObservation` | sampler와 적분 coverage 설정 |
| `staticRouting`, `staticRoutingValidatedAt` | 읽기 전용 배분 선언과 검증 시각 |

sample의 observation60초, control10초, comparison600초, margin29ms는 설정 예시다. 전체 sample은 [scheduler 구성](../../../config/samples/serving-scheduler.json)을 따른다.

Serving Pod의 request와 limit은 frozen Actor memory를 유지한다. queue bytes는 `min(min(servingMemoryBytes,memoryLimit−measuredPeak)/2,native.MaxFrameBytes)`다. 양의 headroom이 필요하며 peak에 servingMemoryBytes를 더해 Pod limit을 새로 만들지 않는다.

profile 후보와 PrepareSpec, 비용과 wall meter는 검증 측정과 metricSources에서 도출한다. 수동 profile 목록이나 별도 NodeActuation 선언은 없다. 전력 요청 가능성은 DeviceClass와 actuation policy, 실제 readback을 따른다.

## 설정 수락과 동시성

GET의 settings와 staticRouting, powerObservation과 ETag는 같은 ConfigMap 응답이다. meters와 accepted catalog는 별도 수락 revision이다. 적용 시점은 각 수락 revision에서 확인한다.

PUT은 `SchedulerSettings`만 받는다. `staticRouting`과 `staticRoutingValidatedAt`은 null을 포함한 존재 자체를 `400 InvalidBody`로 거절한다. 미선언 reason도 거절한다. 배분은 [operations](scheduler-operations.md#수동-원자-실행)의 route/unroute/release만 쓴다.

`If-Match` 누락은428, stale과 충돌은409다. 검증 Principal의 groups/extra로 정확한 namespace/name ConfigMap update SAR를 추가 확인한다. 사용자 포괄 권한이나 owner SA 권한으로 대신하지 않는다.

최초 완전 refresh 뒤 PUT은 수락된 typed catalog와 preparation에 정책을 동기 적용한다. 200의 appliedAt은 정책 수락이며 다음 Tick이 소비한다. queue cap, 초기 margin과 occupancy fallback(`defaultDispatchOccupancyNanos`)도 갱신한다. 미수락 desired의 reserved나 전력, static routing을 실행하지 않는다.

원격 preparation은 별도 직렬 잠금에서 만들고 게시 직전 ConfigMap RV를 확인한다. 실패, 취소와 구버전 준비는 기존 accepted를 보존한다. full acceptance의 configVersion은 PUT ETag로 바꾸지 않는다. profile ticker는 이후 외부 변경을 수락하고 control loop는 accepted 입력으로 계속한다.

설정 intent는 effect 전에 기록하고 완료 기록 실패로 이미 수락한 effect를 rollback하지 않는다. 응답 본문과 RV는 mutation lock 안에서 동결하고 느린 HTTP write는 lock 밖에서 수행한다.

## API

| 경로 | 의미 |
|---|---|
| `GET /api/v1/scheduler` | settings, snapshot, decision, actions, results와 costIssues |
| `GET /api/v1/scheduler/settings` | 운영 설정과 읽기 전용 배분 선언 |
| `GET /api/v1/scheduler/state` | 현재 판단과 적용 상태 |
| `PUT /api/v1/scheduler` 또는 `/api/v1/scheduler/settings` | 설정 검증, 저장과 정책 수락 |
| `POST /api/v1/scheduler/operations` | prepare/remove/route/unroute/release/reset/power |
| `GET /api/v1/scheduler/profiles` | Query 소유 profile, preparation과 insufficiency |
| `GET /api/v1/scheduler/catalog-read` | Query owner 전용 private reporting와 accepted snapshot |
| `GET /api/v1/namespaces/{namespace}/measurement-coverage` | Query 소유 현재 측정 커버리지 |
| `GET /api/v1/pools[/{uid}]` | 실제 소속. 없는 활성 풀은 PoolNotFound |
| `GET /api/v1/observations/load` | 모든 UID 유입과 실행 rate, assignment |
| `GET /api/v1/observations/scheduler` | 판단과 제어 원시 이력 |
| `GET /api/v1/observations/power` | raw 적분과 coverage, 전체와 활성 풀 |

제어 기록(`SchedulerControlObservation`)은 평가가 고른 target을 실행 전에 버리면(계획한 Node 변경, 구성 변경, 판단 저장 실패) 그 target의 동작을 `discardedActions`(action 객체 목록. 판단의 `target.actions`와 같은 모양)에 남기고 사유를 `error`에 남긴다. 실행한 판단은 비어 있다. tick의 `evaluateNanos`는 그 판단의 평가 하나다.

측정 생성과 삭제, 공개 Query 응답은 [측정 API](measurement-api.md)에 둔다. ChillServer는 공개 Query route의 인증과 proxy를 소유하며 Query는 Serving 패키지를 import하지 않는다.

## 현재 상태와 catalog

decision은 keep, target, Workload 제어 상태, capacity, search와 제외 이유를 연결한다. capacity는 period, route 시각, UID별 rate와 queued, profile routingRate와 retainedRoutingRate, 정수 weights를 제공한다. capacity의 `rate`는 계획 부하(`plannedPerSecond`)에 부하 창 시작 전부터 기다리는 요청을 창 길이로 나눠 더한 값이다. `search.loads[].windowStart`는 워크로드의 부하 창 시작이고, 같은 행의 `received`, `accepted`, `computeInputs`, `inputsPerSecond`는 그 시작부터 센 값이다(관측 창 전체가 아니다). `inputsPerSecond`는 관측 부하이고 에너지가 쓴다. `plannedPerSecond`는 `computeInputs`의 포아송 도착률 정확 위쪽 신뢰 한계(수준은 SLO 백분위가 남기는 몫)인 계획 부하이고 용량, 경로 가중과 재생이 쓴다([계획기](analytic-planner.md#수요와-비교-모집단)). `search.loads[].changed`는 이번 판단이 그 워크로드의 부하 변화를 감지했을 때 참이다. snapshot `loadChangedAt`은 앞선 판단이 감지한 도착률 변화 시각(UID별)이다. snapshot `decidedFor`는 구성을 마지막으로 정한 대상(제어 Workload 정의 identity의 정렬 목록)이고 부하 변화를 감지하거나 설정이 바뀌면 비워진다. decision `decidedFor`는 keep이 SLO를 지키는 동안 에너지 탐색을 한 판단에만 있다([계획기](analytic-planner.md#탐색과-예산)).

`ComparedNodes`는 keep 외 적격 계획이 있는 Node다. expectedJoules도 이 집합을 합한다. 전체 풀 실측과 구분한다. `missingCells`는 decision 전체에서 중복 제거하며 energyComparison과 undecidableCandidates는 정수 `missingCellRefs`로 참조한다. keep 충족 상태의 비-exact 새 operation 후보는 `replaySkipped:true`일 수 있다.

snapshot reservations는 owner, nodes, workloadUIDs, podUIDs, instances, frozen target과 reason이다. target은 예약 목표다. 실행 종료 뒤에도 unknown 원격 effect는 예약에 남는다. State는 현재 장부에서 예약을 재투영하되 snapshot.at과 과거 decision을 새 관측으로 표시하지 않는다.

인스턴스 `routable`은 현재 새 요청의 양수 분배와 Ready, Stopped, owner와 모델 적격성으로 계산한다. accepted 요청의 drain용 보존 route는 새 요청 가능으로 세지 않는다. Pod Ready와 새 정책 ACK도 별도다.

keep과 target의 Workload별 `feedback`은 replay 예측이다. 실행 중 serving과 같고 이번 부하 창에 측정이 있으면 같은 항목의 `measured{definitionID,serving[{profileID,maxBatch,weight}],onTimeRate,since,population,onTime,late,satisfied}`로 판정한다. 측정은 실행 중 serving이 `since`(부하 창 시작과 마지막 동작 끝 가운데 늦은 쪽)부터 관측 끝까지 제어 주기 하나(관측 창이 더 짧으면 관측 창) 이상 정해져 있고 client 보고가 백분위를 식별할 만큼 있을 때만 있다([측정의 존재 조건](analytic-planner.md#slo-판정과-후보-순서)). `satisfied`는 `onTime`이 `population`에서 유의하게 모자라지 않다는 뜻이다(정확 단측 이항 검정, 수준은 SLO 백분위가 남기는 몫을 관측 창 하나를 보는 판단 수로 나눈 값). 측정이 없으면 replay가 판정한다. keep과 같은 serving의 `satisfied`는 같은 수준의 검정을 창의 관측 도착에 진행 요청을 더한 n = `observedArrivals + population − replayedArrivals`(창 안에서 받아 아직 진행 중인 요청은 둘 다에 든다)에 옮긴 replay의 정시 비율에 적용한 결과다. 이때 기한 내 건수 n × `onTime / population`은 실수일 수 있고, 꼬리는 이항 아래 꼬리의 연속 확장(정규화 불완전 베타 함수)이다. 그 밖의 `satisfied`는 replay의 순위 규칙이다([SLO 판정](analytic-planner.md#slo-판정과-후보-순서)). 그래서 `satisfied`가 참인 항목의 `onTime`이 순위 규칙에 모자랄 수 있다. `measured`의 JSON 형태는 유지한다. snapshot과 decision에는 `measurements` 배열이 없다. keep `status`는 판정 결과다. snapshot action의 `endedAt`은 끝난 action의 종료 시각이며 없으면 종료 미상이다. arrival의 `clientOutcome`과 `clientElapsedNanos`는 capture까지 도착한 첫 client 보고이며 메모리 snapshot에만 있다. 저장 기록과 조회 API의 snapshot에는 arrival이 없다. 이전 `measurements` 필드가 있는 snapshot은 현재 계약의 strict decoder에서 거절되므로 현재 계약으로 새로 capture한다.

decision의 `committed`는 준비 중이지만 예약된 target의 인스턴스로서 keep과 target의 예측이 Ready로 세는 인스턴스의 ID 목록이다. 없으면 비어 있다. keep의 `instances`와 `routing`은 실행 중 구성 그대로다.

private catalog-read의 reporting과 accepted는 독립 revision이다. source 일부 실패나 preparation 문제는 per-source issue이며 필수 read와 설정, meter, 저장 실패는 adoption을 중단한다. 이전 accepted가 남아도 현재 reporting에 수락을 추정하지 않는다.

`accepted.dispatchOccupancy`가 실제 선택된 d와 provenance의 권위다. profile median, default 순이다.

## 제어 시간과 탐색 진단

round는 호출 시간과 오류, Tick은 판단 처분을 소유한다. `control.tickAt`으로 round와 Tick을, `control.decisionAt`으로 Tick과 decision을 연결한다. 전체 분모에는 오류, Keep, fallback과 중도 반환을 포함한다.

| scope 또는 필드 | 측정 경계 |
|---|---|
| round | application lock 대기, Admit, Tick, unlock. admitError와 tick error 분리 |
| tick | controller lock 대기, capture, evaluate, publish, record, launch와 unlock |
| continue | capture와 publish, launch. 신규 평가 처분 없음 |
| capture | window, refreshList, sourceProbe, rest |
| window | barrier, scan, cache, decode, join, sort의 배타 하위 시간 |
| refreshList | Node, Pod, source resource, DeviceClass와 Service List |
| decision evaluationTiming | preparation, search, payback와 projection의 배타 단계 |

완료 행 자신의 제출, 비동기 영속 완료와 물리 전환 완료는 그 행 elapsed 밖이다. round의 Tick 시간에는 Tick 완료 행 제출이 포함된다. 하위 시간과 backend 부분집합을 전체에 중복 가산하지 않으며 병렬 worker CPU 시간의 합으로 해석하지 않는다.

`search.startedAt/finishedAt`은 실제 탐색 UTC 경계, durationNanos는 같은 구간 monotonic이다. examined는 node-plan 수다. 이웃 탐색 evaluated는 초기 keep/empty를 뺀 sweep 평가 수이며 증분 전략의 exactEvaluated는 keep seed와 replay 생략도 포함한 정밀 판정 수다.

증분 surrogateElapsedNanos와 exactElapsedNanos는 search 안의 부분집합이다. 후자는 keep seed, 정밀 funnel과 fallback, backend 후처리를 포함한다. 탐색하지 않은 기록이나 과거 raw에 시간을 합성하지 않는다.

증분 전략의 `search.rounds`는 같은 판단 안에서 후보를 생성한 순회 수이고 `search.supplyCorrection`은 Workload UID별 재생 공급 보정 `c_w`(1 미만만)다. 보정 규칙은 [계획기 설계](analytic-planner.md#탐색과-예산)를 따른다. 평가 수, 시간과 steps는 모든 순회의 합이며 각 step의 `round`가 순회를 구분한다. 앞 순회에서 판정한 계획은 다시 세거나 제외 수에 넣지 않는다. budgetCut과 terminationReason은 마지막 순회의 값이고 각 step의 budgetCut은 잘린 순회의 마지막 점에 붙는다. key, joules, start, fallback, finalists와 funnel 진단은 선택된 정밀 결과를 낸 순회의 값이다.

## 이력과 compact 조회

scheduler history는 `[from,to)` 사건시각을 필터한다. 기본과 asc는 append 순, desc는 사건시각 내림차순과 append offset 내림차순이다. `filter`는 all, decision-action, decision, decision-change, action, snapshot, settings, power, other다. decision-change는 target이 있고 그 target이 keep 계획이 아닌 decision, 곧 구성을 바꾸는 판단만 선택한다. Keep, Pending과 keep target의 Overload는 제외된다. uid는 명시 Workload 관계만 선택한다.

미지원 값과 중복 key, 빈 UID와 잘못된 문자열은 InvalidQuery다. cursor는 같은 query의 선택 결과 offset이며 `event.offset`은 필터 전 원본 offset이다. 원본 상세는 filter/order/uid 없이 limit1과 원본 offset으로 읽는다.

full은 원본이다. compact는 profile dictionary와 ref를 제공하고 현재 상태의 options와 arrivals를 null, 정확한 count로 투영한다. raw duration 벡터를 생략해도 durationSampleCount를 유지한다. history dictionary는 원본 profile을 유지하며 compact plan의 생략은 원본 기록을 바꾸지 않는다.

summary의 decision은 `at`, `status`, `reasons`(원본 decision과 같은 문자열, 없으면 생략), `targetKeep`(target이 keep 계획이면 true, 다른 계획이면 false, target이 없으면 생략), `keepExpectedJoules`와 `targetExpectedJoules`(저장된 keep/target 후보의 `expectedJoules`, J, keep target은 원본 상세처럼 keep 후보의 값, 저장값이 없으면 생략하고0을 만들지 않음), `evaluationElapsedNanos`(원본 decision의 판단 소요 시간, ns, 0이면 생략)와 `workloads`만 담는다. 후보 본문은 decode하지 않는다. summary의 action은 `id`, `kind`, `node`, `phase`, `startedAt`, 종료가 기록된 경우 `completedAt`과 저장된 expected operation의 `workloadUID`(없으면 prepare owner UID, live action과 같은 규칙)와 `workloadUIDs`를 담고 없으면 생략한다. 종료된 action의 summary `phase`는 live 사건과 같은 판정으로 `completed` 또는 `failed`다. 접수·삭제 요청의 종료는 물리 측정 완료를 뜻하지 않으며, 원래 phase와 오류는 원본 상세에 보존한다. summary의 workloads는 저장 원본 순서와 reason을 유지하고 catalog 재복원으로 바꾸지 않는다. decoded request/client cache는 설정 rolling span을 보유하며 cold scan은 cache lock 밖이다.

power 조회는 accepted meter 구성을 atomic하게 고정하고 긴 scheduler 잠금을 기다리지 않는다. 실제 source, raw gap과 coverage가 판정 근거다. 오래된 source를 현재 meter로 대입하거나 결손을0으로 표시하지 않는다.
