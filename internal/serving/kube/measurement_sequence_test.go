package kube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	servingops "github.com/lab-paper-code/chill/internal/serving/operations"
	servingstate "github.com/lab-paper-code/chill/internal/serving/state"

	edge "github.com/lab-paper-code/chill/api/v1alpha1"
	"github.com/lab-paper-code/chill/internal/evidencestore"
	native "github.com/lab-paper-code/chill/internal/firstfloor"
	chillmeta "github.com/lab-paper-code/chill/internal/metadata"
	"github.com/lab-paper-code/chill/internal/metricobserver"
	profilingrun "github.com/lab-paper-code/chill/internal/profiling/run"
	"github.com/lab-paper-code/chill/internal/serving"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	testOperationConflict = "OperationConflict"
	testNodeBusy          = "NodeBusy"
	testInvalidInput      = "InvalidInput"
)

// memEvidence is an in-memory evidence store.
type memEvidence struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (m *memEvidence) PutImmutable(_ context.Context, identity evidencestore.ObjectIdentity, r io.Reader) (evidencestore.Receipt, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return evidencestore.Receipt{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[identity.Key] = raw
	return evidencestore.Receipt{Object: identity}, nil
}

func (m *memEvidence) List(_ context.Context, prefix string) ([]evidencestore.ObjectIdentity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var identities []evidencestore.ObjectIdentity
	for key, raw := range m.objects {
		if strings.HasPrefix(key, prefix) {
			identities = append(identities, evidencestore.ObjectIdentity{Store: "evidence", Key: key, Size: int64(len(raw))})
		}
	}
	return identities, nil
}

func (m *memEvidence) sequence(t *testing.T, id string) OperationSequence {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	var sequence OperationSequence
	if err := json.Unmarshal(m.objects[OperationSequencePrefix+id+".json"], &sequence); err != nil {
		t.Fatalf("sequence record %s: %v", id, err)
	}
	return sequence
}

// writeLog records, in API order, every taint write and serving Pod create
// and delete on the Node.
type writeLog struct {
	mu     sync.Mutex
	events []string
}

func (l *writeLog) add(event string) {
	l.mu.Lock()
	l.events = append(l.events, event)
	l.mu.Unlock()
}

// overlaps replays the log: a serving Pod created while the Node is tainted,
// or a taint added while a serving Pod exists, is an overlap.
func (l *writeLog) overlaps() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var bad []string
	tainted, pods := false, 0
	for i, e := range l.events {
		switch e {
		case "taint+":
			if pods > 0 {
				bad = append(bad, fmt.Sprintf("%d taint added with %d serving Pods", i, pods))
			}
			tainted = true
		case "taint-":
			tainted = false
		case "pod+":
			if tainted {
				bad = append(bad, fmt.Sprintf("%d serving Pod created on a tainted Node", i))
			}
			pods++
		case "pod-":
			pods--
		}
	}
	return bad
}

// podsInKube creates Pods in the Kubernetes fake, which the Node checks read.
type podsInKube struct {
	client.Client
	create func(*core.Pod) error
}

func (c podsInKube) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if pod, ok := obj.(*core.Pod); ok {
		return c.create(pod)
	}
	return c.Client.Create(ctx, obj, opts...)
}

// sequenceHarness keeps serving Pods in the Kubernetes fake only, logs the
// writes and stops a prepare right after its Pod is created.
func sequenceHarness(t *testing.T) (*admissionHarness, *writeLog, *memEvidence) {
	t.Helper()
	h := newAdmissionHarness(t)
	log := &writeLog{}
	evidence := &memEvidence{objects: map[string][]byte{}}
	h.kube.PrependReactor("patch", "nodes", func(action ktesting.Action) (bool, runtime.Object, error) {
		if strings.Contains(string(action.(ktesting.PatchAction).GetPatch()), profilingrun.MeasurementTaintKey) {
			log.add("taint+")
		} else {
			log.add("taint-")
		}
		return false, nil, nil
	})
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	h.kube.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		log.mu.Lock()
		defer log.mu.Unlock()
		err := h.kube.Tracker().Delete(pods, action.GetNamespace(), action.(ktesting.DeleteAction).GetName())
		if err == nil {
			log.events = append(log.events, "pod-")
		}
		return true, nil, err
	})
	h.kube.PrependReactor("create", "services", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("stop after Pod creation")
	})
	h.controller.store.client = podsInKube{Client: h.controller.store.client, create: func(pod *core.Pod) error {
		log.mu.Lock()
		defer log.mu.Unlock()
		pod.UID = types.UID(pod.Name + "-created-pod")
		pod.Labels[servingstate.InstancePodUIDLabel] = string(pod.UID)
		err := h.kube.Tracker().Create(pods, pod, pod.Namespace)
		if err == nil {
			log.events = append(log.events, "pod+")
		}
		return err
	}}
	h.controller.mu.Lock()
	h.controller.config.Evidence, h.controller.config.EvidenceStore = evidence, "evidence"
	h.controller.config.MeterSource = func(metricobserver.SourceIdentity) (metricobserver.Source, error) {
		return nil, errors.New("no meter in this test")
	}
	h.controller.state.Snapshot = serving.SchedulerSnapshot{
		Workloads: []*serving.Definition{{Name: "w", UID: "w-uid", Admission: serving.Admission{Policy: serving.AdmissionPolicyReject, MaxQueuedRequests: 1024}}},
		Nodes:     []serving.SchedulerNode{{Node: serving.NodeReference{Name: "node", UID: "node-uid"}, Ready: true}},
	}
	spec := measuredCPUPreparationFixture()
	h.controller.config.Preparations = map[string]servingstate.PrepareSpec{spec.Instance.Profile.ID: spec}
	h.controller.mu.Unlock()
	if err := h.controller.runtime.Publish(h.controller.state.Snapshot.Workloads[0]); err != nil {
		t.Fatal(err)
	}
	return h, log, evidence
}

// manualPrepareHarness adds the DeviceClass whose Fixed mode the fixture
// profile was measured in, and gives the snapshot Node what a capture of the
// fixture Node reads: its memory and that mode.
func manualPrepareHarness(t *testing.T) (*admissionHarness, *writeLog) {
	t.Helper()
	h, log, _ := sequenceHarness(t)
	_, node, _, class := observerSourceFixture()
	h.create(&class)
	h.controller.mu.Lock()
	h.controller.state.Snapshot.Nodes[0].MemoryBytes = uint64(node.Status.Allocatable.Memory().Value())
	h.controller.state.Snapshot.Nodes[0].PowerMode = class.Spec.PowerModes[0].Name
	h.controller.mu.Unlock()
	return h, log
}

var testNode = serving.NodeReference{Name: "node", UID: "node-uid"}

func manualPrepare() servingstate.ManualOperation {
	return servingstate.ManualOperation{Kind: servingstate.OperationPrepare, WorkloadUID: "w-uid", ProfileID: measuredCPUPreparationFixture().Instance.Profile.ID, Node: testNode, Reason: "exercise manual preparation"}
}

func errorCode(err error) string {
	var domain *serving.Error
	if errors.As(err, &domain) {
		return domain.Code
	}
	return ""
}

// Power change before measurement admission: a pending power change keeps the
// Node from a measurement; once granted, serving power changes are refused.
func TestOrderPowerChangeThenAdmission(t *testing.T) {
	h, _, _ := sequenceHarness(t)
	h.setNode(func(n *core.Node) { pendingNode(n, lowMode, time.Now()) })
	if _, err := h.controller.ExecuteManual(context.Background(), manualPrepare()); errorCode(err) != testNodeBusy {
		t.Fatalf("manual prepare admitted over a pending power change: %v", err)
	}
	h.setNode(func(n *core.Node) { n.Labels[chillmeta.PowerModeState] = chillmeta.PowerModeFailed })
	h.create(baselineRoot("idle", time.Now()))
	h.admit()
	if h.holder() == "" {
		t.Fatal("not granted")
	}
	if err := h.controller.operations.ChangePower(context.Background(), testNode, "", lowMode, time.Minute); !errors.Is(err, servingops.ErrNodeInMeasurement) {
		t.Fatalf("serving power change on a measured Node: %v", err)
	}
	if _, err := h.controller.ExecuteManual(context.Background(), manualPrepare()); errorCode(err) != testOperationConflict {
		t.Fatalf("manual prepare on a measured Node: %v", err)
	}
}

// Tick during a measurement: the measured Node is a measurement Node in the
// snapshot and launch starts nothing on a Node a run holds.
func TestOrderTickDuringMeasurement(t *testing.T) {
	h, _, _ := sequenceHarness(t)
	h.create(baselineRoot("idle", time.Now()))
	h.admit()
	snapshot, err := h.controller.capture(context.Background(), time.Now(), h.controller.config)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Nodes) != 1 || !snapshot.Nodes[0].Measurement {
		t.Fatalf("measured Node not marked: %+v", snapshot.Nodes)
	}
	release := make(chan struct{})
	h.controller.startNodeRun(servingstate.Operation{ID: "held", Kind: operationCostKind, Node: testNode}, SchedulerControllerConfig{},
		func(context.Context, *servingstate.OperationResult) error { <-release; return nil })
	defer close(release)
	h.controller.launch(h.controller.ctx, serving.SchedulerCandidate{ID: "target", Actions: []serving.Action{{ID: "remove", Kind: servingstate.OperationRemove, Node: testNode, Instance: "p/c"}}}, h.controller.config)
	h.controller.mu.Lock()
	_, launched := h.controller.runs["remove"]
	h.controller.mu.Unlock()
	if launched {
		t.Fatal("launch acted on a Node a measurement run holds")
	}
}

// Measurement end before a power change: hand-back waits for the power change
// in flight, serving power changes stay refused until the taint is removed.
func TestOrderMeasurementEndThenPowerChange(t *testing.T) {
	h, _, _ := sequenceHarness(t)
	root := baselineRoot("idle", time.Now())
	h.create(root)
	h.admit()
	h.setNode(func(n *core.Node) { pendingNode(n, lowMode, time.Now()) })
	h.complete(root)
	if err := h.controller.Admit(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if h.holder() == "" {
		t.Fatal("hand-back did not wait for the power change in flight")
	}
	if _, err := h.controller.operations.AdmittedNode(context.Background(), testNode); !errors.Is(err, servingops.ErrNodeInMeasurement) {
		t.Fatalf("serving power change admitted before the taint was removed: %v", err)
	}
	h.setNode(func(n *core.Node) { n.Labels[chillmeta.PowerModeState] = chillmeta.PowerModeSuccess })
	h.admit()
	if h.holder() != "" {
		t.Fatal("taint kept after the power change settled")
	}
	if _, err := h.controller.operations.AdmittedNode(context.Background(), testNode); err != nil {
		t.Fatalf("serving power change refused after hand-back: %v", err)
	}
}

func TestManualOperationGuards(t *testing.T) {
	h, _ := manualPrepareHarness(t)
	h.controller.mu.Lock()
	h.controller.state.Snapshot.Workloads = append(h.controller.state.Snapshot.Workloads, &serving.Definition{Admission: serving.Admission{Policy: serving.AdmissionPolicyReject, MaxQueuedRequests: 1024}, Name: "auto", UID: "auto"})
	h.controller.state.Snapshot.Instances = []serving.SchedulerInstance{{ID: "p/c", Node: testNode, WorkloadUID: "foreign-workload"}, {ID: "q/c", Node: testNode}}
	h.controller.state.Snapshot.Routing = map[string]map[string]int32{"w-uid": {"q/c": 1}}
	h.controller.config.Settings.AutonomousWorkloads = []string{"auto"}
	h.controller.mu.Unlock()
	for name, tc := range map[string]struct {
		request servingstate.ManualOperation
		code    string
	}{
		"shared":     {servingstate.ManualOperation{Kind: servingstate.OperationRemove, WorkloadUID: "w-uid", Node: testNode, Instance: "p/c", Reason: "refuse foreign owner"}, testOperationConflict},
		"routed":     {servingstate.ManualOperation{Kind: servingstate.OperationRemove, WorkloadUID: "w-uid", Node: testNode, Instance: "q/c", Reason: "refuse routed removal"}, testOperationConflict},
		"autonomous": {servingstate.ManualOperation{Kind: servingstate.OperationRemove, WorkloadUID: "auto", Node: testNode, Instance: "q/c", Reason: "refuse autonomous workload"}, testOperationConflict},
		"unknown":    {servingstate.ManualOperation{Kind: servingstate.OperationPrepare, WorkloadUID: "w-uid", ProfileID: "missing", Node: testNode, Reason: "refuse unknown profile"}, testInvalidInput},
	} {
		if _, err := h.controller.manualOperationLocked(context.Background(), tc.request, h.controller.config, h.controller.state.Snapshot); errorCode(err) != tc.code {
			t.Fatalf("%s refused for wrong reason: got %v, want %s", name, err, tc.code)
		}
	}
	var callbacks []servingstate.OperationResult
	h.controller.config.OnAction = func(result servingstate.OperationResult) error {
		callbacks = append(callbacks, result)
		return nil
	}
	result, err := h.controller.ExecuteManual(context.Background(), manualPrepare())
	if err != nil || !strings.Contains(result.Error, "stop after Pod creation") {
		t.Fatalf("prepare did not reach Pod creation: %+v %v", result, err)
	}
	if len(callbacks) != 2 || !callbacks[0].StartedAt.Equal(callbacks[1].StartedAt) || !result.StartedAt.Equal(callbacks[0].StartedAt) {
		t.Fatalf("manual operation changed live action identity between start and completion: %+v", callbacks)
	}
	pod, err := h.kube.CoreV1().Pods("chill-system").Get(context.Background(), measuredCPUPreparationFixture().Name, meta.GetOptions{})
	if err != nil || len(pod.OwnerReferences) != 1 || pod.OwnerReferences[0].UID != "w-uid" {
		t.Fatalf("prepared Pod %+v %v", pod, err)
	}
}

// Manual preparation judges the captured budget: the Node's instances enter
// with their memory and GPU, whichever was prepared first, and a Pod that is
// no instance and holds a GPU closes the Node.
func TestManualPrepareJudgesCapturedBudget(t *testing.T) {
	gpu := serving.SchedulerAllocation{MemoryBytes: 256 << 20, GPUUUID: "gpu-0"}
	cpu := serving.SchedulerAllocation{MemoryBytes: 256 << 20}
	for _, tc := range []struct {
		name             string
		existing, wanted serving.SchedulerAllocation
		nodeReason       string
		refusal          string
	}{
		{"CPU beside GPU", gpu, cpu, "", ""},
		{"GPU beside CPU", cpu, gpu, "", ""},
		{"same GPU", gpu, gpu, "", "ExclusiveGPUInfeasible"},
		{"memory sum", cpu, serving.SchedulerAllocation{MemoryBytes: 900 << 20}, "", "MemoryBudgetInfeasible"},
		{"GPU Pod outside the instances", cpu, cpu, serving.NodePlacementBudgetUnavailable, serving.NodePlacementBudgetUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := manualPrepareHarness(t)
			spec := h.controller.config.Preparations[manualPrepare().ProfileID]
			spec.Instance.Allocation = tc.wanted
			h.controller.config.Preparations[manualPrepare().ProfileID] = spec
			snapshot := h.controller.state.Snapshot
			node := snapshot.Nodes[0]
			node.GPUUUIDs = []string{"gpu-0"}
			if tc.nodeReason != "" {
				node.Reasons = []string{tc.nodeReason}
			}
			snapshot.Nodes = []serving.SchedulerNode{node}
			snapshot.Instances = []serving.SchedulerInstance{{ID: "existing", Node: testNode, Allocation: tc.existing}}
			_, err := h.controller.manualOperationLocked(context.Background(), manualPrepare(), h.controller.config, snapshot)
			if tc.refusal == "" && err != nil || tc.refusal != "" && (errorCode(err) != testOperationConflict || !strings.Contains(err.Error(), tc.refusal)) {
				t.Fatalf("got %v, want refusal %q", err, tc.refusal)
			}
		})
	}
}

// The preparation Pod is named from the profile alone: a second prepare of a
// profile is refused at admission, whichever Workload asks.
func TestManualPrepareRefusesSecondInstanceOfProfile(t *testing.T) {
	h, log := manualPrepareHarness(t)
	ctx := context.Background()
	pod, _, _, _ := observerSourceFixture()
	pod.Name = h.controller.config.Preparations[manualPrepare().ProfileID].Name
	pod.OwnerReferences = []meta.OwnerReference{{APIVersion: edge.GroupVersion.String(), Kind: "Workload", Name: "w", UID: "w-uid"}}
	if _, err := h.kube.CoreV1().Pods(pod.Namespace).Create(ctx, pod, meta.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	snapshot := h.controller.state.Snapshot
	snapshot.Workloads = append(slices.Clone(snapshot.Workloads), &serving.Definition{Name: "other", UID: "other-uid", Admission: serving.Admission{Policy: serving.AdmissionPolicyReject, MaxQueuedRequests: 1024}})
	before := len(h.kube.Actions())
	for _, uid := range []string{"w-uid", "other-uid"} {
		request := manualPrepare()
		request.WorkloadUID = uid
		_, err := h.controller.manualOperationLocked(ctx, request, h.controller.config, snapshot)
		if errorCode(err) != testOperationConflict || !strings.Contains(err.Error(), "already has an instance") {
			t.Fatalf("second prepare of the profile for %s: %v", uid, err)
		}
	}
	for _, action := range h.kube.Actions()[before:] {
		if action.GetVerb() != "get" && action.GetVerb() != listVerb {
			t.Fatalf("refused prepare caused a Kubernetes effect: %s %s", action.GetVerb(), action.GetResource().Resource)
		}
	}
	if len(log.events) != 0 {
		t.Fatalf("refused prepare wrote %v", log.events)
	}
}

// A profile measured in another mode than the Node reads back would never
// become Ready: it is refused before any Pod exists.
func TestManualPrepareRefusesOtherPowerMode(t *testing.T) {
	h, log := manualPrepareHarness(t)
	ctx := context.Background()
	h.controller.config.Preparations[manualPrepare().ProfileID].Instance.Profile.Condition.PowerMode = lowMode
	if _, err := h.controller.ExecuteManual(ctx, manualPrepare()); errorCode(err) != testOperationConflict {
		t.Fatalf("prepare in another power mode: %v", err)
	}
	if len(log.events) != 0 {
		t.Fatalf("refused prepare wrote %v", log.events)
	}
}

func manualBatchPreparation(t *testing.T) (*admissionHarness, servingstate.PrepareSpec) {
	t.Helper()
	h, _ := manualPrepareHarness(t)
	spec := h.controller.config.Preparations[manualPrepare().ProfileID]
	spec.Instance.Profile.Batches = []serving.BatchProfile{
		catalogHydratedBatch(t, serving.BatchProfile{Batch: 1, ServiceSamples: catalogServiceSamples(1000), InputSlopeJoules: catalogTestSlope("1"), SaturationJoulesPerInput: catalogTestEnergy(1)}),
		catalogHydratedBatch(t, serving.BatchProfile{Batch: 2, ServiceSamples: catalogServiceSamples(2000), InputSlopeJoules: catalogTestSlope("1"), SaturationJoulesPerInput: catalogTestEnergy(1)}),
		catalogHydratedBatch(t, serving.BatchProfile{Batch: 4, ServiceSamples: catalogServiceSamples(4000), InputSlopeJoules: catalogTestSlope("1"), SaturationJoulesPerInput: catalogTestEnergy(1)}),
	}
	spec.Instance.MaxBatch, spec.Config.Policy.MaxBatchSize = 4, 4
	spec.Instance.Profile.Condition.Firstfloor.MaxBatchSize = 4
	spec.Instance.Profile.RuntimeMetadata.InitializedBatches = []int{1, 2, 3, 4}
	spec.Config.Inputs, spec.Config.Outputs = []string{"input"}, []string{"output"}
	spec.Config.RunnerCommand, spec.Config.RunnerTimeoutMS = []string{"runner"}, 1000
	spec.Config.MaxQueueRequests, spec.Config.MaxQueueBytes, spec.Config.MaxRequestBytes = 4, 1024, 1024
	spec.Config.BatchSizes, spec.Config.MaxBatchSize = []int{1, 2, 3, 4}, 4
	h.controller.config.Preparations[spec.Instance.Profile.ID] = spec
	return h, spec
}

func TestManualPrepareAppliesMeasuredMaxBatch(t *testing.T) {
	for _, cap := range []int{1, 2, 4} {
		t.Run(fmt.Sprint(cap), func(t *testing.T) {
			h, template := manualBatchPreparation(t)
			request, err := servingstate.DecodeManualOperation(json.RawMessage(fmt.Sprintf(
				`{"kind":"prepare","workloadUID":"w-uid","profileID":%q,"node":{"name":"node","uid":"node-uid"},"maxBatch":%d,"reason":"restore comparison state"}`,
				template.Instance.Profile.ID, cap)))
			if err != nil {
				t.Fatal(err)
			}
			operation, err := h.controller.manualOperationLocked(context.Background(), request, h.controller.config, h.controller.state.Snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if operation.Prepare.Instance.MaxBatch != cap || operation.Prepare.Config.Policy.MaxBatchSize != cap {
				t.Fatalf("maxBatch was not applied to instance and policy: %+v", operation.Prepare)
			}
			if _, err := h.controller.operations.PrepareInstance(context.Background(), *operation.Prepare); err == nil || !strings.Contains(err.Error(), "stop after Pod creation") {
				t.Fatalf("preparation did not persist its native config: %v", err)
			}
			cm := &core.ConfigMap{}
			if err := h.controller.store.client.Get(context.Background(), client.ObjectKey{Namespace: "chill-system", Name: template.Name}, cm); err != nil {
				t.Fatal(err)
			}
			var applied native.Config
			if err := json.Unmarshal([]byte(cm.Data["config.json"]), &applied); err != nil || applied.Policy.MaxBatchSize != cap {
				t.Fatalf("persisted maxBatch = %d, want %d: %v", applied.Policy.MaxBatchSize, cap, err)
			}
			pod, node, _, _ := observerSourceFixture()
			profile := operation.Prepare.Instance.Profile
			physical := serving.InstanceState{ID: "pod-uid/containerd://running", PodUID: string(pod.UID),
				Node: template.Instance.Node, Profile: profile.ID, Ready: true,
				Native: &native.State{Ready: true, Metadata: native.Metadata{
					MaxQueueRequests: 4, MaxBatchSize: 4, Policy: applied.Policy,
				}}}
			snapshot := serving.SchedulerSnapshot{}
			sn := serving.SchedulerNode{Node: template.Instance.Node}
			captureNodePods(&snapshot, &sn, node, &core.PodList{Items: []core.Pod{*pod}},
				map[string]serving.InstanceState{physical.ID: physical}, map[string]*serving.Profile{profile.ID: profile})
			if len(snapshot.Instances) != 1 || snapshot.Instances[0].ID != physical.ID || snapshot.Instances[0].MaxBatch != cap {
				t.Fatalf("physical policy maxBatch was not reflected in snapshot: %+v", snapshot.Instances)
			}
			if original := h.controller.config.Preparations[template.Instance.Profile.ID]; original.Instance.MaxBatch != 4 || original.Config.Policy.MaxBatchSize != 4 {
				t.Fatal("manual cap changed the planner preparation template")
			}
		})
	}
}

func TestManualPrepareRejectsUnmeasuredMaxBatch(t *testing.T) {
	for _, cap := range []int{-1, 0, 3, 5} {
		t.Run(fmt.Sprint(cap), func(t *testing.T) {
			h, _ := manualBatchPreparation(t)
			request := manualPrepare()
			request.MaxBatch = &cap
			before := len(h.kube.Actions())
			_, err := h.controller.manualOperationLocked(context.Background(), request, h.controller.config, h.controller.state.Snapshot)
			if errorCode(err) != testInvalidInput {
				t.Fatalf("unmeasured maxBatch %d was not refused: %v", cap, err)
			}
			for _, action := range h.kube.Actions()[before:] {
				if action.GetVerb() != "get" {
					t.Fatalf("refused maxBatch caused a Kubernetes effect: %s %s", action.GetVerb(), action.GetResource().Resource)
				}
			}
		})
	}
}

// Tens of concurrent admissions, hand-backs and manual
// prepares on one Node never let a serving Pod and the measurement taint
// coexist: every path goes through the single writer.
func TestConcurrentRequestsNeverOverlapMeasurementAndServing(t *testing.T) {
	h, log := manualPrepareHarness(t)
	for i := range 5 {
		h.create(baselineRoot(fmt.Sprintf("idle-%d", i), time.Now().Add(time.Duration(i)*time.Second)))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	worker := func(n int, body func()) {
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ctx.Err() == nil {
					body()
				}
			}()
		}
	}
	worker(10, func() { _, _ = h.controller.ExecuteManual(ctx, manualPrepare()) })
	worker(2, func() { _ = h.controller.Admit(ctx) })
	// Finish granted measurements, queue new ones and remove prepared
	// instances, as their owners would.
	queued := 5
	worker(1, func() {
		queued++
		_ = h.controller.store.client.Create(ctx, baselineRoot(fmt.Sprintf("idle-%d", queued), time.Now()))
		var baselines edge.ModelLoadedIdleBaselineList
		if h.controller.store.client.List(ctx, &baselines) == nil {
			for i := range baselines.Items {
				b := &baselines.Items[i]
				if granted, _, _ := profilingrun.Admission(b.Annotations); granted && b.Status.Phase == "" {
					b.Status.Phase = edge.ModelLoadedIdleBaselinePhaseComplete
					_ = h.controller.store.client.Update(ctx, b)
				}
			}
		}
		if pods, err := h.kube.CoreV1().Pods("chill-system").List(ctx, meta.ListOptions{}); err == nil {
			for _, p := range pods.Items {
				_ = h.kube.CoreV1().Pods("chill-system").Delete(ctx, p.Name, meta.DeleteOptions{})
			}
		}
		time.Sleep(time.Millisecond)
	})
	wg.Wait()
	h.controller.wg.Wait()
	counts := map[string]int{}
	for _, e := range log.events {
		counts[e]++
	}
	if counts["taint+"] == 0 || counts["pod+"] == 0 {
		t.Fatalf("both paths must run: %v", counts)
	}
	if bad := log.overlaps(); len(bad) > 0 {
		t.Fatalf("measurement and serving overlapped: %v (events %v) %v", bad, counts, log.events[:20])
	}
}
