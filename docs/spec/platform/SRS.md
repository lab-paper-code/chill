# 노드 전력 제어 SRS

## NVIDIA 고정 클럭 제어. NVIDIA discrete GPU 클럭

일반 전력 모드의 제어 범위는 [구성 선택](../04_configuration_selection.md)을 따른다. 이 절은 [Node Power Actuation Boundary](../../adr/0015-node-power-actuation-boundary.md)의 NVIDIA 호스트 어댑터 계약이다.

#### 승인된 단일 GPU 고정 클럭
승인된 DeviceClass, 모드와 Node에서만 GPU 인덱스 0에 `nvidia-smi -lgc min,max`를 적용한다. 지원 범위는 단일 GPU, min=max, mode 생략(드라이버 기본 알고리즘 0)만 지원한다. 다중 GPU, 범위와 명시적 mode 필드는 변경 전에 거부한다.
#### 독립 클럭 조회와 안정화
새 요청은 순간 MHz가 같아도 잠금 명령을 적용하고, 명령 종료와 독립적인 조회로 graphics와 SM의 현재 MHz가 모두 요청한 값인지 확인한 뒤 기존 settling을 거쳐 성공을 보고한다. 이미 성공한 동일 요청의 agent 재시작만 재적용하지 않는다. N/A, GPU 수 불일치, 값 불일치를 성공으로 처리하지 않는다. 현재 클럭을 관측하며, 잠금 레지스터 읽기나 잠금 정책 자체의 증명을 주장하지 않는다. 모드 요청이 없는 상태는 원시 MHz 관측과 별개로 `fixed`로 판별한다.
#### 클럭 실패 복원과 결과
적용 명령 실패와 read-back 불일치 시 적용 전 현재 클럭이 선언된 잠금 모드이면 그 모드로 복원하고 다시 읽는다. 그 외에는 `-rgc`로 드라이버 기본 정책을 요청하고 실제 현재 클럭을 보존한다. 실패와 복원 실패를 함께 보고하고 측정을 허용하지 않는다. 드라이버가 잠금 조회를 제공하지 않으므로 `-rgc` exit만으로 잠금 해제 검증 성공을 주장하지 않는다.
#### 재시작과 재부팅의 상태 구분
이미 성공한 요청의 agent 재시작은 호스트를 변경하지 않고 재조회하며, 미완료 새 요청은 내구 기록에 따라 적용을 진행한다. 재부팅은 드라이버 기본 정책으로 돌아오며 기존 성공 상태를 재적용하지 않는다. bootID와 새 관측으로 기존 측정 근거와 구분하고, 새 모드를 요구하면 새 요청을 제출한다. 이전 모드 복원은 [Transition Ownership Boundary](../../adr/0018-transition-ownership-boundary.md)의 별도 전환 요청이며 런타임 컨테이너 종료에 의존하지 않는다.
#### NVIDIA 호스트 접근과 운영 권한
NVIDIA 호스트 접근은 Jetson과 분리한다. node-agent와 필요 시 operator 이미지만 재빌드한다. 서빙은 선언된 실행 이미지를 사용하고 프로파일은 측정한 실행 이미지를 기록한다. 실행 이미지 변경은 별도 승인과 측정 영향 검토를 거친다. 실제 배포와 호스트 변경과 전환 비용 측정은 승인받은 운영 담당 한 명만 직렬로 수행한다.

## 수용 시나리오

| 시나리오 | 결과 | 요구사항 |
|---|---|---|
| 1500 → 900 MHz | graphics=SM=900 독립 조회 및 settling 뒤 성공; 역방향 새 요청으로 1500 복원 | [승인된 단일 GPU 고정 클럭](#승인된-단일-gpu-고정-클럭), [독립 클럭 조회와 안정화](#독립-클럭-조회와-안정화) |
| 명령 권한 거절과 지원 안 되는 값과 N/A | 실패와 복원 결과 보존, 측정 시작 금지 | [승인된 단일 GPU 고정 클럭](#승인된-단일-gpu-고정-클럭), [독립 클럭 조회와 안정화](#독립-클럭-조회와-안정화), [클럭 실패 복원과 결과](#클럭-실패-복원과-결과) |
| 1500 요청 후 300 조회 | 성공 금지, 이전 선언 모드 복원 또는 기본 정책 reset, 복원 실패도 보존 | [독립 클럭 조회와 안정화](#독립-클럭-조회와-안정화), [클럭 실패 복원과 결과](#클럭-실패-복원과-결과) |
| agent 재시작과 호스트 재부팅 | 재시작은 적용 0회, 재부팅은 새 bootID와 실제 MHz 기록; 암묵 재적용 금지 | [재시작과 재부팅의 상태 구분](#재시작과-재부팅의-상태-구분) |

## 설정 소유권과 관측 정책 기록

#### 배포 환경값과 패키징 소유권
registry, Node, 외부 endpoint와 namespace는 배포와 실험의 환경 입력에서 선택한다. 장비 catalog와 내부 mount, port, UID 및 artifact 경로는 각 선언과 패키징 계약을 따른다. 실제값과 동결 경로는 [Configuration Ownership and Freezing Paths](../../adr/0031-configuration-ownership-and-freezing.md)와 [설정 소유권 설계](../../design/serving/configuration-hardcoding.md)를 따른다.
#### 자원 관측 주기와 시각 기록
Node sampleInterval/batchInterval은 배포 설정에서 선택하고 원시 관측에는 sampledAt/receivedAt을 기록한다. 두 시각만으로 선택 주기와 전송 실패에 따른 결손을 구별하지 않는다. 관측 주기의 출처는 배포 설정이며 command timeout과 Job overhead/deadline은 각 실행 설정을 따른다.

| 수용 시나리오 | 결과 | 요구사항 |
|---|---|---|
| 승인 overlay 경로, revision, release와 namespace를 지정해 비교 | 실제 배포 입력과 렌더 차이, 적용한 실행 이미지와 관측 설정을 확인 | [배포 환경값과 패키징 소유권](#배포-환경값과-패키징-소유권) |
| 서로 다른 sampleInterval/batchInterval 선택 | 배포 설정과 두 관측 시각 및 Node identity를 보존하고 전송 실패 구간을 결손으로 표시 | [자원 관측 주기와 시각 기록](#자원-관측-주기와-시각-기록) |

[설정 소유권 설계](../../design/serving/configuration-hardcoding.md)를 따른다.
