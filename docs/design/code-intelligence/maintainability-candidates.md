# CHILL 유지보수성 개선 후보: Before / After

상태: 검토용 제안.
Operations의 객체 client 전달 방식을 검토한다.
Before는 소스에서 확인한 구조다. After의 경로와 이름, 기대 효과는 **[INFERENCE]**인 설계 제안이다.
구현 범위와 최종 이름은 후보를 작업으로 선택할 때 확정한다.

## C4: Operations의 실제 객체 client 의존성 명시

**판정: 보류.** 전달용 계약 제거의 이점과 공유 client 및 테스트 fixture 전환 비용을 함께 비교한 뒤 재검토한다.

### 현재 근거

[`operations/dependencies.go`][S11]의 `objectStore`는 `Client() client.Client` 한 메서드를 선언한다.
[`Operations`][S12]는 이 계약을 보관하고 실제 객체 접근에는 `o.Store.Client()`를 사용한다.
Pod 생성, UID 조건 삭제, routing 저장 등은 이미 Operations 역할 파일에서 수행한다.
이 계약이 노출하는 능력은 반환된 Kubernetes 객체 client의 능력이다.

### Before / After: 보류 중인 검토안

| Before: 현재 | After: 제안 |
|---|---|
| 생성자 인자 `store objectStore` | 생성자 인자 `kubeObjects client.Client` |
| `Operations.Store` | `Operations.KubeObjects` |
| `o.Store.Client().Patch(...)` | `o.KubeObjects.Patch(...)` |
| 조립 위치에서 `store` 전달 | 같은 위치에서 `store.Client()` 전달 |

재검토안은 forwarding 계약을 제거하고 직접 client 인스턴스를 받는다.
`KubeObjects`는 Kubernetes 객체 client를 뜻하며, 조립 코드의 S3 `objects`와 구분한다.
`Kube` typed client, `removalState`, `sourceObserver`, Runtime과 reservation 소유권은 유지한다.

**기대 효과:** 생성자와 필드에서 실제 외부 의존성을 읽을 수 있고, 전달 전용 계약 하나가 줄어든다.
**구조 변화:** 기술 의존성과 객체 전달 방식의 명료화. 객체 client의 접근 권한은 현재와 같다.

### 보존할 경계

- [조립 위치][S13]의 `newSchedulerService`에서 기존 client 인스턴스를 전달한다.
- 생성자와 `Operations{Store: ...}` 직접 초기화, 실제 역할 파일, 테스트 소비자를 함께 전환한다.
- [routing 저장 실패 테스트][S14]의 `TestUnroutePersistenceFailureIsNotSuccessfulACK`은 생성 이후 Store 내부 client를 교체한다.
- [reservation tick 테스트][S23]의 `TestTickIndependentExpansionExecutesNativeBeforePowerCompletesAC39`와 [측정 순서 테스트][S24]의 fixture도 기존 Store client를 바꿔 Pod 생성 interceptor와 로그를 연결한다.
- After에서는 생성 시 보관한 client와 이후 Store에 지정한 client가 달라질 수 있다. Operations, Store, Observer가 사용하는 연결과 interceptor가 적용되는 위치를 fixture 단위로 함께 맞춘다.
- 전체 호출자 조사에는 생성 후 Store client 대입도 포함하며, 실행 영향은 구현 후 확인한다.
- typed-nil 거부, UID precondition, optimistic patch, finalizer와 404 확인, Runtime retirement 순서를 유지한다.

전달용 인터페이스 제거는 단순화 효과가 있다. 현재 객체 접근 권한과 Kubernetes 의존성은 그대로이며, 테스트의 연결 방식까지 바꾸는 비용을 포함해 보류한다.
참고 사례인 [KEDA v2.21.0의 operator 조립 코드][R4]는 `NewScaleHandler(...)`로 만든 handler를 reconciler의 `ScaleHandler` 필드에 전달한다. CHILL의 현재 조립 위치도 명시적이며, 이 사례는 생성과 의존성 전달을 한곳에 두는 방식의 참고다.

## 유지할 구조와 구현 시 확인 범위

- 기존 기능별 패키지 배치와 [승인된 import 방향][S18]을 유지한다. 새 역할 파일은 현재 패키지 안에 둔다.
- Runtime의 요청, instance, routing 상태와 lock, observation 경계를 같은 소유권 아래 유지한다.
- API와 저장 형태, 불변 실행 조건, 측정과 결과 판정의 의미를 보존한다. 저장 변경은 [ADR 0019][S19]를 따른다.

Go 구현 변경은 관련 focused test와 저장소의 lint, test, architecture 규칙을 적용한다.
동작 테스트와 live cluster 검증은 구현 작업에서 수행한다.

[R4]: https://github.com/kedacore/keda/blob/626ded5d783108bedf647e20bbc83f8e458e02e4/cmd/operator/main.go#L294-L305
[S11]: ../../../internal/serving/operations/dependencies.go
[S12]: ../../../internal/serving/operations/operations.go
[S13]: ../../../cmd/chill-server/scheduler_wiring.go
[S14]: ../../../internal/serving/kube/operations_test.go
[S18]: ../../../.go-arch-lint.yml
[S19]: ../../adr/0019-durable-stored-contract-compatibility.md
[S23]: ../../../internal/serving/kube/reservation_tick_test.go
[S24]: ../../../internal/serving/kube/measurement_sequence_test.go
