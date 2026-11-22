package serving

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lab-paper-code/chill/internal/evidencestore"
	"github.com/lab-paper-code/chill/internal/firstfloor"
	"github.com/lab-paper-code/chill/internal/modelcompat"
	derivation "github.com/lab-paper-code/chill/internal/profiling/derivation"
)

const (
	schedulerTestNewModel    = "new-model"
	schedulerTestSecondMeter = "wall-n2"
	schedulerTestNewInstance = "new"
	schedulerTestOther       = "other"
	schedulerTestEcoMode     = "eco"
)

func schedulerFixture() (SchedulerSettings, SchedulerSnapshot) {
	at := time.Unix(100, 0)
	s := SchedulerSettings{ObservationWindow: 100 * time.Millisecond, ControlInterval: time.Second, ComparisonPeriod: 100 * time.Millisecond, MaxReplicas: 2, MaxInstances: 4, AutonomousWorkloads: []string{"w1"}, CapacityMinimumRequests: 50, PlanSearchWorkers: 2, Controls: SchedulerControls{Placement: true, Resources: true, Replicas: true, Routing: true, Batching: true, Power: true, Membership: true}}
	estimates := schedulerEstimateSettingsForTest()
	s.DefaultOperationCost, s.DefaultIdlePower = estimates.DefaultOperationCost, estimates.DefaultIdlePower
	s.CapacityGridSteps, s.CapacityBisectionWidth, s.CapacityTailSamples = 20, .005, 100
	s.PlanSearchStrategy, s.PlanSearchEvaluations, s.PlanExactFinalists, s.PlanPolishActive = "v1", 500000, 16, 4
	s.SLOPriorityStrategy, s.WorkloadPriority = "excess", []string{}
	node := SchedulerNode{Node: NodeReference{Name: "node1", UID: "n1"}, PowerMode: "fixed", SwitchableModes: []string{"fixed", schedulerTestEcoMode}, Ready: true, MemoryBytes: 10000, ObservedAt: at}
	image := "registry/model@sha256:" + strings.Repeat("a", 64)
	settings := &modelcompat.FirstfloorSettings{MaxBatchSize: 1, MaxQueueSize: 100}
	path := ModelPath{Name: "cpu", Artifact: "model", Files: []string{"/model"}, Format: "onnx", Image: image, RuntimeFamily: "firstfloor", Backend: "ort-cpu", Firstfloor: settings}
	d := &Definition{Name: "workload", UID: "w1", Generation: 1, Model: Model{Name: "model", UID: "m", Generation: 1, Paths: []ModelPath{path}}, Preprocessor: Preprocessor{Name: "pre", Input: []RawField{{Name: "x", Format: "UTF8", MaxBytes: 16}}, Output: []RawField{{Name: "y", Format: "UTF8"}}}, Dataset: &DatasetReference{Name: "data", UID: "data-uid"}, SLO: SLO{Percentile: 95, TargetLatency: 100 * time.Millisecond}, Admission: Admission{Policy: AdmissionPolicyReject, MaxQueuedRequests: 1024}}
	p := &Profile{ID: "profile", NodeName: node.Node.Name, Condition: derivation.CurvePlanSpec{LogicalModel: "model", NodeUID: node.Node.UID, DeviceClass: "cpu", RuntimeFamily: "firstfloor", Backend: "ort-cpu", RuntimeImage: image, Firstfloor: settings, PowerMode: "fixed", PlannedBatchSizes: []int{1}, Preprocessor: derivation.CurvePreprocessorContract{Name: "pre", Inputs: []string{"x"}, Outputs: []string{"y"}}, ActiveProtocol: derivation.CurveProtocolContract{Dataset: &derivation.CurveDatasetContract{Name: "data", UID: "data-uid"}}, Artifact: derivation.CurveArtifactContract{Name: "model", ExecutionPath: "cpu", Files: []string{"/model"}, Image: image}}, Power: schedulerTestPower(12), MeasuredAt: at, Reference: evidencestore.ObjectIdentity{Store: "raw", Key: "curve", Size: 1}, Evidence: []evidencestore.ObjectIdentity{{Store: "raw", Key: "profile", Size: 1}}, Batches: []BatchProfile{schedulerTestBatchProfile(BatchProfile{Batch: 1, InputSlopeJoules: schedulerTestSlope(1), MemoryBytes: 100}, []float64{float64(10 * time.Millisecond)})}}
	p.RuntimeMetadata = &firstfloor.RuntimeMetadata{Runtime: "onnxruntime", RuntimeVersion: "1.19.0", ModelFiles: []string{"/model/model"}, Inputs: []string{"x"}, Outputs: []string{"y"}, Providers: []string{"CPUExecutionProvider"}, Device: "cpu", CPUAffinity: []int{0}, IntraOpThreads: 1, InterOpThreads: 1, InitializedBatches: []int{1}, WarmupIterations: 1}
	// A ready actor was warmed, so it always has a last service end.
	idle := int64(0)
	i := SchedulerInstance{ID: "i1", Node: node.Node, Profile: p, WorkloadUID: d.UID, Allocation: SchedulerAllocation{MemoryBytes: 1000}, Ready: true, Routable: map[string]bool{d.UID: true}, Capacity: 100, Weight: 1, MaxBatch: 1, ObservedAt: at, LastServiceEndAgeNanos: &idle, ArrivalAgesMS: map[string][]float64{}, IdleMeter: "wall-n1", IdleScope: schedulerNodeWallScope}
	b := NodeBaseline{ID: "unloaded-n1", Node: node.Node, PowerMode: "fixed", Watts: 10, Meter: "wall-n1", Scope: schedulerNodeWallScope, MeasuredAt: at, Reference: evidencestore.ObjectIdentity{Store: "raw", Key: "idle"}}
	b.Reference.Size = 1
	p.Evidence[0].Size = 1
	snap := SchedulerSnapshot{At: at, ObservationEnd: at, Workloads: []*Definition{d}, Nodes: []SchedulerNode{node}, Instances: []SchedulerInstance{i}, Options: []SchedulerOption{{Instance: i, CompatibleUIDs: []string{d.UID}}}, Baselines: []NodeBaseline{b}}
	return s, snap
}

// schedulerTestFloor identifies the 99th percentile, the highest the tests use.
const schedulerTestFloor = 459

// Synthetic policy fixtures give one service law at every gap: the durations
// repeat in whole cycles, all at gap 0, until the 99th percentile's sample
// floor is covered. Real evidence never receives fabricated gap/trial fields.
// A batch without a saturation input rate gets the one its service implies,
// b inputs per mean service time, so node power picks the batch that covers a
// rate as a session profile does.
func schedulerTestBatchProfile(batch BatchProfile, durations []float64) BatchProfile {
	batch.ServiceSamples = nil
	for len(batch.ServiceSamples) < schedulerTestFloor {
		for _, duration := range durations {
			gap := int64(0)
			batch.ServiceSamples = append(batch.ServiceSamples,
				firstfloor.ServiceSample{ServiceDurationNanos: int64(duration), PrecedingIdleNanos: &gap, TrialID: "synthetic"})
		}
	}
	if batch.SaturationInputRate == nil && batch.Batch > 0 {
		mean := 0.0
		for _, duration := range durations {
			mean += duration / float64(len(durations))
		}
		rate := float64(batch.Batch) * 1e9 / mean
		batch.SaturationInputRate = &rate
	}
	return schedulerTestPairedBatch(batch, batch.ServiceSamples)
}

// A fixture batch that names no input slope has an identified zero slope, the
// energy such fixtures had before the slope replaced the per-input energy. One
// that names no saturation energy per input ranks by its slope's value, the
// order these fixtures were written against.
func schedulerTestPairedBatch(batch BatchProfile, samples []firstfloor.ServiceSample) BatchProfile {
	if batch.InputSlopeJoules == nil {
		batch.InputSlopeJoules = schedulerTestSlope(0)
	}
	if slope, ok := batch.InputSlopeJoules.Value(); ok && batch.SaturationJoulesPerInput == nil {
		batch.SaturationJoulesPerInput = &slope
	}
	batch.ServiceSamples = samples
	var err error
	batch.ServiceDistribution, err = firstfloor.NewServiceDistribution(samples)
	if err != nil {
		panic(err)
	}
	return batch
}

// Offline captures must carry the same paired evidence as the live catalog.
func schedulerHydrateCapture(t *testing.T, snapshot SchedulerSnapshot) {
	t.Helper()
	hydrate := func(p *Profile) {
		if p == nil {
			return
		}
		for j := range p.Batches {
			b := &p.Batches[j]
			if b.ServiceDistribution != nil {
				continue
			}
			var err error
			b.ServiceDistribution, err = firstfloor.NewServiceDistribution(b.ServiceSamples)
			if err != nil {
				t.Fatalf("capture requires current paired service evidence for profile %s batch %d: %v", p.ID, b.Batch, err)
			}
		}
	}
	for _, i := range snapshot.Instances {
		hydrate(i.Profile)
	}
	for _, o := range snapshot.Options {
		hydrate(o.Instance.Profile)
	}
}

func schedulerRequireEstimate(t *testing.T, c SchedulerCandidate, uid string) SchedulerEstimate {
	t.Helper()
	for _, e := range c.SLO {
		if e.UID == uid || e.Definition == uid {
			return e
		}
	}
	t.Fatalf("missing UID or definition %s in %+v", uid, c)
	return SchedulerEstimate{}
}
func schedulerRequireReason(t *testing.T, reasons []string, prefix string) {
	t.Helper()
	for _, r := range reasons {
		if strings.HasPrefix(r, prefix) {
			return
		}
	}
	t.Fatalf("missing %s in %v", prefix, reasons)
}

// schedulerTestSeed seeds every replay in these tests.
const schedulerTestSeed = 42

// schedulerObservedLoadsForTest is the snapshot's loads replayed as observed:
// the replay timing these tests pin follows the observed arrivals, not their
// compression to the planned rate (TestPlannedLoadIsThePoissonUpperLimit).
func schedulerObservedLoadsForTest(settings SchedulerSettings, snapshot SchedulerSnapshot) []SchedulerLoad {
	loads := schedulerSearchPopulation(context.Background(), settings, snapshot).Loads
	for k := range loads {
		loads[k].PlannedPerSecond = loads[k].InputsPerSecond
	}
	return loads
}

// schedulerKeepForTest replays the snapshot's keep candidate (continuing an
// in-progress target) once and returns it with its SLO estimates.
func schedulerKeepForTest(t testing.TB, settings SchedulerSettings, snapshot SchedulerSnapshot) SchedulerCandidate {
	t.Helper()
	keep := SchedulerCandidate{ID: "keep", Keep: true, Nodes: snapshot.Nodes, Instances: snapshot.Instances, Routing: schedulerInstanceRouting(context.Background(), snapshot.Workloads, snapshot.Instances)}
	for uid, routing := range snapshot.Routing {
		keep.Routing[uid] = routing
	}
	keep, err := schedulerReplayEstimate(context.Background(), settings, snapshot, schedulerObservedLoadsForTest(settings, snapshot), keep, schedulerTestSeed, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return keep
}

func schedulerReplayForTest(s SchedulerSettings, snap SchedulerSnapshot, c SchedulerCandidate) schedulerReplayResult {
	result, err := schedulerReplay(context.Background(), s, snap, schedulerObservedLoadsForTest(s, snap), c, rand.New(rand.NewPCG(schedulerTestSeed, 0)), nil, nil)
	if err != nil {
		panic(err)
	}
	return result
}

// Native batching ranks batch sizes by the saturation energy per input, not
// the input slope: the policy carries that energy, a batch without one is
// refused, and a negative one is refused.
func TestReplayPolicyCarriesSaturationEnergy(t *testing.T) {
	minus, zero, one := -1.0, 0.0, 1.0
	for _, energy := range []*float64{&minus, &zero, &one, nil} {
		_, snapshot := schedulerFixture()
		instance := snapshot.Instances[0]
		instance.Profile.Batches[0].InputSlopeJoules = schedulerTestSlope(7)
		instance.Profile.Batches[0].SaturationJoulesPerInput = energy
		reasons, _ := schedulerValidateService(instance, nil)
		if rejected := slices.Contains(reasons, "MissingServiceEnergyEvidence:"+instance.ID); rejected != (energy == nil || *energy < 0) {
			t.Fatalf("energy %v: %v", energy, reasons)
		}
		if policy := schedulerPolicy(instance); energy != nil && policy.Batches[0].EnergyPerItemJ != *energy || energy == nil && !math.IsNaN(policy.Batches[0].EnergyPerItemJ) {
			t.Fatalf("policy energy %g for saturation energy %v", policy.Batches[0].EnergyPerItemJ, energy)
		}
	}
}

func TestPlannerConsumesAdmittedDistributionWithoutProvenanceReadmission(t *testing.T) {
	settings, snapshot := schedulerFixture()
	profile := snapshot.Instances[0].Profile
	profile.Evidence = nil
	for index := range profile.Batches[0].ServiceSamples {
		profile.Batches[0].ServiceSamples[index].TrialID = ""
	}
	decision := capacityDecideForTest(t, settings, snapshot)
	if slices.Contains(decision.Reasons, "MissingProfileEvidence:i1") || slices.Contains(decision.Reasons, "InvalidServiceSample:i1") {
		t.Fatalf("planner re-admitted sample provenance: %+v", decision)
	}
	keep := schedulerKeepForTest(t, settings, snapshot)
	if keep.ExpectedJoules == nil || !schedulerFinite(*keep.ExpectedJoules) || *keep.ExpectedJoules <= 0 {
		t.Fatalf("admitted numeric distribution stopped supporting replay: %+v", keep)
	}
}

func schedulerTestCPU(i SchedulerInstance) SchedulerInstance {
	p := *i.Profile
	p.ID += "-other-cpu"
	if p.RuntimeMetadata != nil {
		metadata := *p.RuntimeMetadata
		metadata.CPUAffinity = []int{1}
		p.RuntimeMetadata = &metadata
	}
	i.Profile = &p
	return i
}

func TestSchedulerWindowPopulationAndZeroSample(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	d := snap.Workloads[0]
	d.Admission.Policy = AdmissionPolicyDelay // this regression measures retained late timing
	start := snap.ObservationEnd.Add(-s.ObservationWindow)
	snap.Arrivals = []SchedulerArrival{{At: start.Add(-time.Nanosecond), Definition: d, Accepted: true}, {At: start, Definition: d, Accepted: true}, {At: start.Add(time.Millisecond), Outcome: "malformed"}, {At: snap.ObservationEnd, Definition: d, Accepted: true}}
	snap.At = snap.At.Add(20 * time.Millisecond)
	late := snap.ObservationEnd.Add(time.Millisecond)
	snap.Outstanding = []SchedulerRequest{
		{ID: "old", Definition: d, ReceivedAt: start.Add(-time.Second),
			Elapsed: snap.At.Sub(start.Add(-time.Second)), Phase: phasePending},
		{ID: "after-cutoff", Definition: d, QueueOrder: 1, ReceivedAt: late,
			Elapsed: snap.At.Sub(late), Phase: phasePending},
	}
	search := schedulerSearchPopulation(context.Background(), s, snap)
	if search.Received != 2 || search.Accepted != 1 || search.ComputeInputs != 1 {
		t.Fatalf("wrong population %+v", search)
	}
	e := schedulerRequireEstimate(t, schedulerKeepForTest(t, s, snap), d.UID)
	if e.Samples != 3 || e.ExpectedNanos == nil || *e.ExpectedNanos < float64(time.Second) {
		t.Fatalf("outstanding frozen timing lost: %+v", e)
	}
	snap.Arrivals = nil
	snap.Outstanding = nil
	empty := schedulerKeepForTest(t, s, snap)
	e = schedulerRequireEstimate(t, empty, d.UID)
	if e.Samples != 0 || e.ExpectedNanos != nil {
		t.Fatalf("empty percentile must be null: %+v", e)
	}
	if joules := *empty.ExpectedJoules; math.Abs(joules-1.2) > 1e-9 {
		t.Fatalf("empty serving still consumes physical idle: %+v", empty)
	}
}

func TestSchedulerRejectsInvalidDefinitionAdmission(t *testing.T) {
	for _, source := range []string{"workload", "outstanding", "arrival"} {
		t.Run(source, func(t *testing.T) {
			for _, admission := range []Admission{
				{}, {Policy: "Unknown", MaxQueuedRequests: 1},
				{Policy: AdmissionPolicyReject}, {Policy: AdmissionPolicyDelay, MaxQueuedRequests: -1},
			} {
				settings, snapshot := schedulerFixture()
				d := *snapshot.Workloads[0]
				d.Admission = admission
				switch source {
				case "workload":
					snapshot.Workloads[0] = &d
				case "outstanding":
					snapshot.Outstanding = []SchedulerRequest{{ID: "queued", Definition: &d, ReceivedAt: snapshot.At, Phase: phasePending}}
				case "arrival":
					snapshot.Arrivals = []SchedulerArrival{{ID: "offered", Definition: &d, At: snapshot.At, Compute: true}}
				}
				decision, err := EvaluateScheduler(context.Background(), settings, snapshot)
				if err != nil {
					t.Fatal(err)
				}
				schedulerRequireReason(t, decision.Reasons, DefinitionAdmissionInvalid+":"+d.Identity())
				if decision.Target != nil || decision.Keep.ExpectedJoules != nil {
					t.Fatalf("invalid definition reached replay: %+v", decision)
				}
			}
		})
	}
}

func TestSchedulerObservationTimeBounds(t *testing.T) {
	for _, source := range []string{
		"missing cutoff", "future cutoff", "future node", "missing node time", "future instance", "missing instance time",
	} {
		t.Run(source, func(t *testing.T) {
			settings, snapshot := schedulerFixture()
			reason := "UnknownOrFutureObservationWindow"
			switch source {
			case "missing cutoff":
				snapshot.ObservationEnd = time.Time{}
			case "future cutoff":
				snapshot.ObservationEnd = snapshot.At.Add(time.Nanosecond)
			case "future node", "missing node time":
				snapshot.Nodes[0].ObservedAt = snapshot.At.Add(time.Nanosecond)
				if source == "missing node time" {
					snapshot.Nodes[0].ObservedAt = time.Time{}
				}
				reason = "UnknownOrFutureNode:" + snapshot.Nodes[0].Node.Name
			case "future instance", "missing instance time":
				snapshot.Instances[0].ObservedAt = snapshot.At.Add(time.Nanosecond)
				if source == "missing instance time" {
					snapshot.Instances[0].ObservedAt = time.Time{}
				}
				reason = "UnknownOrFutureInstance:" + snapshot.Instances[0].ID
			}
			decision, err := EvaluateScheduler(context.Background(), settings, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			schedulerRequireReason(t, decision.Keep.Reasons, reason)
			if decision.Target != nil || decision.Keep.ExpectedJoules != nil {
				t.Fatalf("unknown or future observation became actionable: %+v", decision)
			}
		})
	}
}

// A running batch blocks a queued request of a tighter definition version on
// the same Workload instance: the conditioned residual, then its own service.
func TestSchedulerNonpreemptiveBlockingAndResidual(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	s.ComparisonPeriod = 200 * time.Millisecond
	a := snap.Workloads[0]
	b := *a
	b.Generation++
	b.SLO.TargetLatency = 30 * time.Millisecond
	b.Admission.Policy = AdmissionPolicyDelay
	snap.Workloads = []*Definition{&b}
	snap.Instances[0].Profile.Batches[0] = schedulerTestBatchProfile(snap.Instances[0].Profile.Batches[0], []float64{float64(100 * time.Millisecond)})
	snap.Outstanding = []SchedulerRequest{{ID: "running-a", Definition: a, ReceivedAt: snap.At.Add(-40 * time.Millisecond), Elapsed: 40 * time.Millisecond, Phase: phaseRunning, Instance: "i1", BatchID: "native-7", RunningElapsed: 40 * time.Millisecond}, {ID: "queued-b", Definition: &b, ReceivedAt: snap.At, Phase: "queued", Instance: "i1"}}
	exchangeElapsed := int64(40 * time.Millisecond)
	snap.Outstanding[0].ExchangeElapsedNanos, snap.Outstanding[0].PrecedingIdleNanos = &exchangeElapsed, new(int64)
	zero := 0.0
	snap.Outstanding[0].NativeSenderElapsedMS = &zero
	snap.Outstanding[1].NativeSenderElapsedMS = &zero
	keep := schedulerKeepForTest(t, s, snap)
	e := schedulerRequireEstimate(t, keep, b.Identity())
	if e.ExpectedNanos == nil || *e.ExpectedNanos != float64(160*time.Millisecond) || e.NormalizedExceedance == 0 {
		t.Fatalf("running batch must block B for conditioned 60ms then service 100ms: %+v, reasons=%v", e, keep.Reasons)
	}
	if got := schedulerRequireEstimate(t, keep, a.Identity()); got.ExpectedNanos == nil || *got.ExpectedNanos != float64(100*time.Millisecond) {
		t.Fatalf("frozen running elapsed lost %+v", got)
	}
	exchangeElapsed = int64(100 * time.Millisecond)
	restarted := schedulerKeepForTest(t, s, snap)
	if restarted.ExpectedJoules == nil || len(restarted.Reasons) != 0 {
		t.Fatalf("out-of-range elapsed must use the explicit restart substitute, not invalidate keep: %+v", restarted)
	}
	if !slices.ContainsFunc(restarted.Assumptions, func(a string) bool { return strings.Contains(a, "RunningResidualBeyondSupport") }) {
		t.Fatalf("restart substitute must be recorded: %v", restarted.Assumptions)
	}
}

func TestSchedulerEnergyCountsPhysicalIdleAndInactiveNodesOnce(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	n2 := snap.Nodes[0]
	n2.Node = NodeReference{Name: "node2", UID: "n2"}
	snap.Nodes = append(snap.Nodes, n2)
	b := snap.Baselines[0]
	b.ID = "inactive-idle"
	b.Node = n2.Node
	b.Meter = schedulerTestSecondMeter
	b.Watts = 20
	snap.Baselines = append(snap.Baselines, b)
	if joules := schedulerReplayForTest(s, snap, SchedulerCandidate{Keep: true, Nodes: snap.Nodes, Instances: snap.Instances}).energy; math.Abs(joules-3.2) > 1e-9 {
		t.Fatalf("loaded idle once + whole inactive node once: %g", joules)
	}
	// A measured coexistence baseline replaces, rather than adds to, derived idle.
	b = snap.Baselines[0]
	b.ID = "matched"
	b.State = []string{SchedulerInstanceState(snap.Instances[0])}
	b.Watts = 15
	snap.Baselines = append(snap.Baselines, b)
	if joules := schedulerReplayForTest(s, snap, SchedulerCandidate{Keep: true, Nodes: snap.Nodes, Instances: snap.Instances}).energy; math.Abs(joules-3.5) > 1e-9 {
		t.Fatalf("matching whole state must win: %g", joules)
	}
	snap.Baselines[1].Meter = "wall-n1"
	pending := schedulerReplayForTest(s, snap, SchedulerCandidate{Keep: true, Nodes: snap.Nodes, Instances: snap.Instances})
	schedulerRequireReason(t, pending.reasons, "NonDistinctNodeMeter")
}

func TestSchedulerTransitionWallReplacesBaselineAndReadinessGatesRouting(t *testing.T) {
	s, snap := schedulerFixture()
	target := snap.Instances[0]
	target.ID = schedulerTestNewInstance
	snap.Instances = nil
	snap.Outstanding = nil
	snap.Arrivals = []SchedulerArrival{{At: snap.At.Add(-s.ObservationWindow), Definition: snap.Workloads[0], Accepted: true}}
	cost := OperationCost{ID: schedulerActionPrepare, Node: target.Node, Kind: schedulerActionPrepare, From: "unloaded", To: SchedulerInstanceState(target), Trials: []OperationTrial{{Duration: 20 * time.Millisecond, Joules: 4}}, EnergyScope: "whole-wall", Meter: "wall-n1", Scope: schedulerNodeWallScope, PowerMode: "fixed"}
	snap.Costs = []OperationCost{cost}
	snap.Costs[0].Reference = evidencestore.ObjectIdentity{Store: "raw", Key: schedulerActionPrepare, Size: 1}
	c := SchedulerCandidate{ID: schedulerTestNewInstance, Nodes: snap.Nodes, Instances: []SchedulerInstance{target}}
	c.Actions = schedulerPlan(schedulerEstimateSettingsForTest(), snap, c)
	result := schedulerReplayForTest(s, snap, c)
	if len(result.reasons) > 0 {
		t.Fatalf("replay %v", result.reasons)
	}
	if got := result.samples[snap.Workloads[0].Identity()]; len(got) != 1 || got[0] != float64(30*time.Millisecond) {
		t.Fatalf("route only after 20ms ready, then 10ms service: %v", got)
	}
	// 4J prep REPLACES the 20ms unloaded baseline, 0.96J loaded idle + 1J service.
	if math.Abs(result.energy-5.96) > 1e-9 {
		t.Fatalf("double-counted transition baseline: %g", result.energy)
	}
	snap.Costs = nil
	missing := schedulerReplayForTest(s, snap, c)
	if slices.ContainsFunc(missing.reasons, func(r string) bool { return strings.HasPrefix(r, "MissingOperationCost") }) {
		t.Fatal(missing.reasons)
	}
}

func TestSchedulerPlanSelectsCostByReplayKey(t *testing.T) {
	_, snap := schedulerFixture()
	target := snap.Instances[0]
	target.ID = schedulerTestNewInstance
	current := snap.Instances[0]
	prepare := poolsCost(schedulerActionPrepare, target.Node, "unloaded", SchedulerInstanceState(target), "fixed")
	power := poolsCost(schedulerActionPower, target.Node, "fixed", schedulerTestEcoMode, "")
	snap.Costs = nil
	for _, c := range []struct {
		id, mode string
		state    []string
	}{{"prepare-eco", schedulerTestEcoMode, nil}, {"prepare-fixed", "fixed", nil}} {
		cost := prepare
		cost.ID, cost.PowerMode = c.id, c.mode
		snap.Costs = append(snap.Costs, cost)
	}
	for _, c := range []struct {
		id    string
		state []string
	}{{"power-other", []string{"other"}}, {"power-loaded", []string{SchedulerInstanceState(current)}}} {
		cost := power
		cost.ID, cost.BeforeState = c.id, c.state
		cost.TargetState = c.state
		snap.Costs = append(snap.Costs, cost)
	}
	costOf := func(actions []Action, kind string) string {
		for _, a := range actions {
			if a.Kind == kind {
				return a.CostID
			}
		}
		return ""
	}
	added := schedulerPlan(schedulerEstimateSettingsForTest(), snap, SchedulerCandidate{Nodes: snap.Nodes, Instances: []SchedulerInstance{current, target}})
	if got := costOf(added, schedulerActionPrepare); got != "prepare-fixed" {
		t.Fatalf("prepare cost ignored the Node power mode: %s", got)
	}
	nodes := append([]SchedulerNode(nil), snap.Nodes...)
	nodes[0].PowerMode = schedulerTestEcoMode
	lowered := schedulerPlan(schedulerEstimateSettingsForTest(), snap, SchedulerCandidate{Nodes: nodes, Instances: []SchedulerInstance{current}})
	if got := costOf(lowered, schedulerActionPower); got != "power-loaded" {
		t.Fatalf("power cost ignored the loaded state: %s", got)
	}
}

func TestSchedulerResourcesAndNodeWidePowerPrerequisites(t *testing.T) {
	s, snap := schedulerFixture()
	old := snap.Instances[0]
	other := schedulerTestCPU(old)
	other.ID = schedulerTestOther
	snap.Instances = append(snap.Instances, other)
	target := old
	target.ID = "new-mode"
	p := *old.Profile
	p.ID = "new-profile"
	p.Condition.PowerMode = schedulerTestEcoMode
	target.Profile = &p
	c := SchedulerCandidate{ID: schedulerTestEcoMode, Nodes: append([]SchedulerNode(nil), snap.Nodes...), Instances: []SchedulerInstance{target}}
	c.Nodes[0].PowerMode = schedulerTestEcoMode
	actions := schedulerPlan(schedulerEstimateSettingsForTest(), snap, c)
	drained := map[string]bool{}
	var power Action
	for _, a := range actions {
		if a.Kind == schedulerActionDrain {
			drained[a.ID] = true
		}
		if a.Kind == schedulerActionPower {
			power = a
		}
	}
	if len(power.DependsOn) < 2 {
		t.Fatalf("node action must stop/drain all runners while retaining loaded witnesses: %+v", actions)
	}
	for _, dep := range power.DependsOn {
		if !drained[dep] {
			t.Fatalf("power prereq not node-wide drain: %+v", power)
		}
	}
	snap.Nodes[0].Reserved.MemoryBytes = snap.Nodes[0].MemoryBytes
	reasons := schedulerValidateResources(s, snap.Nodes, snap.Instances)
	schedulerRequireReason(t, reasons, "MemoryBudgetInfeasible")
	// A replacement with insufficient coexistence memory requires removal first.
	snap.Nodes[0].Reserved.MemoryBytes = 0
	snap.Nodes[0].MemoryBytes = old.Allocation.MemoryBytes
	c = SchedulerCandidate{ID: "resize", Nodes: snap.Nodes, Instances: []SchedulerInstance{old}}
	c.Instances[0].ID = "resize-new"
	c.Actions = schedulerPlan(schedulerEstimateSettingsForTest(), snap, c)
	snap.Costs = []OperationCost{{ID: "prep", Node: old.Node, Kind: schedulerActionPrepare, From: "unloaded", To: SchedulerInstanceState(old), Trials: []OperationTrial{{Duration: time.Millisecond, Joules: 1}}, EnergyScope: "whole-wall", Meter: "wall-n1", Scope: schedulerNodeWallScope, PowerMode: "fixed"}}
	c.Actions = schedulerPlan(schedulerEstimateSettingsForTest(), snap, c)
	result := schedulerReplayForTest(s, snap, c)
	if slices.ContainsFunc(result.reasons, func(r string) bool { return strings.HasPrefix(r, "MissingOperationCost") }) {
		t.Fatal(result.reasons)
	}
}

func TestSchedulerInFlightAndReturnPopulation(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	s.CompletionMarginMS = 5
	// E1: dispatched after the native observation, so the native queue does not list it yet.
	snap.Outstanding = []SchedulerRequest{{ID: "in-flight", Definition: snap.Workloads[0], ReceivedAt: snap.At.Add(-5 * time.Millisecond), Elapsed: 5 * time.Millisecond, Phase: phaseAssigned, Instance: "i1"}}
	inFlight := schedulerKeepForTest(t, s, snap)
	e := schedulerRequireEstimate(t, inFlight, snap.Workloads[0].UID)
	if len(inFlight.Reasons) > 0 || e.ExpectedNanos == nil || *e.ExpectedNanos != float64(20*time.Millisecond) {
		t.Fatalf("5ms age + 10ms native service + 5ms margin on its assigned instance: %v %+v", inFlight.Reasons, e)
	}
	call := &Call{
		receipt:            Receipt{ID: "returning", UID: snap.Workloads[0].UID, ReceivedAt: snap.At.Add(-10 * time.Millisecond)},
		definition:         snap.Workloads[0],
		assignment:         &Assignment{Instance: "i1"},
		backendDone:        true,
		exchangeFinishedAt: snap.At.Add(-2 * time.Millisecond),
		progress:           &BackendProgress{Phase: "finished", ExecutionComplete: true, NativeElapsedMS: 6},
	}
	runtime := &Runtime{calls: map[string]*Call{"returning": call}}
	current := runtime.SchedulerInputs(func() time.Time { return snap.At })
	snap.At, snap.Outstanding = current.At, current.Outstanding
	e = schedulerRequireEstimate(t, schedulerKeepForTest(t, s, snap), snap.Workloads[0].UID)
	if e.ExpectedNanos == nil || *e.ExpectedNanos != float64(13*time.Millisecond) {
		t.Fatalf("original 10ms age includes the 2ms response tail; 3ms of the 5ms margin remains: %+v", e)
	}
}

func TestSchedulerRejectedComputeAndCurrentMemoryBudget(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	snap.Arrivals = []SchedulerArrival{{ID: "capacity-rejected", At: snap.At.Add(-s.ObservationWindow), Definition: snap.Workloads[0], Compute: true, Outcome: "QueueFull"}}
	keep := schedulerKeepForTest(t, s, snap)
	e := schedulerRequireEstimate(t, keep, snap.Workloads[0].UID)
	search := schedulerSearchPopulation(context.Background(), s, snap)
	if search.Accepted != 0 || search.ComputeInputs != 1 || e.ExpectedNanos == nil || *e.ExpectedNanos != float64(10*time.Millisecond) {
		t.Fatalf("valid rejected demand must be replayed: %+v %+v", search, e)
	}
	snap.Nodes[0].NonServing = []SchedulerAllocation{{MemoryBytes: snap.Nodes[0].MemoryBytes}}
	blocked := schedulerKeepForTest(t, s, snap)
	schedulerRequireReason(t, blocked.Reasons, "MemoryBudgetInfeasible")
	snap.Nodes[0].NonServing[0].MemoryBytes = 500
	covered := schedulerKeepForTest(t, s, snap)
	if covered.ExpectedJoules == nil {
		t.Fatalf("restored memory should restore evaluability %v", covered.Reasons)
	}
}

func TestSchedulerInProgressPairedContinuationAndCompletedPrerequisite(t *testing.T) {
	s, snap := schedulerFixture()
	target := snap.Instances[0]
	target.ID = schedulerTestNewInstance
	snap.Instances = nil
	snap.Actions = []Action{{ID: "actual-finished-prereq", Kind: schedulerActionStop, Status: schedulerActionComplete}}
	snap.Costs = []OperationCost{{ID: "prep", Node: target.Node, Kind: schedulerActionPrepare, From: "unloaded", To: SchedulerInstanceState(target), PowerMode: "fixed", Trials: []OperationTrial{{Duration: 20 * time.Millisecond, Joules: 4}}, EnergyScope: "whole-wall", Meter: "wall-n1", Scope: schedulerNodeWallScope, Reference: evidencestore.ObjectIdentity{Store: "raw", Key: "prep", Size: 1}}}
	c := SchedulerCandidate{ID: "continue", Nodes: snap.Nodes, Instances: []SchedulerInstance{target}, Actions: []Action{{ID: "actual-running", Kind: schedulerActionPrepare, Node: target.Node, Instance: target.ID, From: "unloaded", To: SchedulerInstanceState(target), CostID: "prep", Status: phaseRunning, Elapsed: 10 * time.Millisecond, DependsOn: []string{"actual-finished-prereq"}}}}
	result := schedulerReplayForTest(s, snap, c)
	if len(result.reasons) > 0 || math.Abs(result.energy-3.08) > 1e-9 {
		t.Fatalf("remaining 10ms 2J + ready 90ms 1.08J, not repeated full action: %+v", result)
	}
	c.Actions[0].Elapsed = 20 * time.Millisecond
	outside := schedulerReplayForTest(s, snap, c)
	if len(outside.reasons) != 0 || len(outside.assumptions) == 0 || outside.energy <= 0 {
		t.Fatalf("elapsed measurement range must yield a labeled estimate: %+v", outside)
	}
}

func TestSchedulerFrozenOldDefinitionPendingSurvivesModelCutover(t *testing.T) {
	s, snap := schedulerFixture()
	old := snap.Workloads[0]
	updated := *old
	updated.Generation++
	updated.Model = old.Model
	updated.Model.Paths = append([]ModelPath(nil), old.Model.Paths...)
	updated.Model.Paths[0].Artifact = schedulerTestNewModel
	snap.Workloads = []*Definition{&updated}
	snap.Outstanding = []SchedulerRequest{{ID: "accepted-before-update", Definition: old, ReceivedAt: snap.At.Add(-5 * time.Millisecond), Elapsed: 5 * time.Millisecond, Phase: "pending"}}
	target := schedulerTestCPU(snap.Instances[0])
	target.ID = schedulerTestNewModel
	p := *target.Profile
	p.ID = "new-profile"
	p.Condition.Artifact.Name = schedulerTestNewModel
	target.Profile = &p
	before := 10.0
	snap.Costs = []OperationCost{{ID: schedulerActionPrepare, Node: target.Node, Kind: schedulerActionPrepare, From: "unloaded", To: SchedulerInstanceState(target), PowerMode: "fixed", BeforeBaselineWatts: &before, Trials: []OperationTrial{{Duration: 5 * time.Millisecond, Joules: 0.2}}, EnergyScope: "whole-wall", Meter: "wall-n1", Scope: schedulerNodeWallScope, Reference: evidencestore.ObjectIdentity{Store: "raw", Key: schedulerActionPrepare, Size: 1}}, {ID: schedulerActionRemove, Node: target.Node, Kind: schedulerActionRemove, From: SchedulerInstanceState(snap.Instances[0]), To: "unloaded", PowerMode: "fixed", BeforeBaselineWatts: &before, Trials: []OperationTrial{{Duration: time.Millisecond, Joules: 0.1}}, EnergyScope: "whole-wall", Meter: "wall-n1", Scope: schedulerNodeWallScope, Reference: evidencestore.ObjectIdentity{Store: "raw", Key: schedulerActionRemove, Size: 1}}}
	c := SchedulerCandidate{ID: "model-cutover", Nodes: snap.Nodes, Instances: []SchedulerInstance{target}}
	c.Actions = schedulerPlan(schedulerEstimateSettingsForTest(), snap, c)
	result := schedulerReplayForTest(s, snap, c)
	samples := result.samples[old.Identity()]
	if len(result.reasons) > 0 || len(samples) != 1 || samples[0] != float64(15*time.Millisecond) {
		t.Fatalf("accepted old definition must execute before its retiring runner stops: %+v", result)
	}
}

func TestSchedulerLoadedPowerWitnessAndNewBundleReadiness(t *testing.T) {
	s, snap := schedulerFixture()
	old := snap.Instances[0]
	target := old
	target.ID = "eco-new"
	p := *old.Profile
	p.ID = "eco-profile"
	p.Condition.PowerMode = schedulerTestEcoMode
	p.Power = schedulerTestPower(8)
	target.Profile = &p
	snap.Options = []SchedulerOption{{Instance: target, CompatibleUIDs: []string{old.WorkloadUID}}}
	unloaded := snap.Baselines[0]
	unloaded.ID = "eco-idle"
	unloaded.PowerMode = schedulerTestEcoMode
	unloaded.Watts = 6
	snap.Baselines = append(snap.Baselines, unloaded)
	snap.Arrivals = []SchedulerArrival{{ID: "arriving", At: snap.At.Add(-s.ObservationWindow), Definition: snap.Workloads[0], Accepted: true}}
	witness := []string{SchedulerInstanceState(old)}
	snap.Costs = []OperationCost{{ID: "power-loaded", Node: old.Node, Kind: schedulerActionPower, From: "fixed", To: schedulerTestEcoMode, BeforeState: witness, TargetState: witness, Trials: []OperationTrial{{Duration: 20 * time.Millisecond, Joules: 2}}, EnergyScope: "whole-wall", Meter: "wall-n1", Scope: schedulerNodeWallScope, Reference: evidencestore.ObjectIdentity{Store: "raw", Key: schedulerActionPower, Size: 1}}, {ID: "remove-old", Node: old.Node, Kind: schedulerActionRemove, From: SchedulerInstanceState(old), To: "unloaded", PowerMode: schedulerTestEcoMode, BeforeState: witness, Trials: []OperationTrial{{Duration: time.Millisecond, Joules: 0.2}}, EnergyScope: "whole-wall", Meter: "wall-n1", Scope: schedulerNodeWallScope, Reference: evidencestore.ObjectIdentity{Store: "raw", Key: schedulerActionRemove, Size: 1}}, {ID: "prepare-eco", Node: old.Node, Kind: schedulerActionPrepare, From: "unloaded", To: SchedulerInstanceState(target), PowerMode: schedulerTestEcoMode, Trials: []OperationTrial{{Duration: 5 * time.Millisecond, Joules: 1}}, EnergyScope: "whole-wall", Meter: "wall-n1", Scope: schedulerNodeWallScope, Reference: evidencestore.ObjectIdentity{Store: "raw", Key: schedulerActionPrepare, Size: 1}}}
	c := SchedulerCandidate{ID: schedulerTestEcoMode, Nodes: append([]SchedulerNode(nil), snap.Nodes...), Instances: []SchedulerInstance{target}}
	c.Nodes[0].PowerMode = schedulerTestEcoMode
	c.Actions = schedulerPlan(schedulerEstimateSettingsForTest(), snap, c)
	result := schedulerReplayForTest(s, snap, c)
	samples := result.samples[snap.Workloads[0].Identity()]
	if len(result.reasons) > 0 || len(samples) != 1 || samples[0] != float64(36*time.Millisecond) {
		t.Fatalf("loaded power 20ms -> remove 1ms -> NEW immutable bundle ready 5ms -> service 10ms: %+v", result)
	}
	snap.Costs[0].BeforeState = nil
	wrong := schedulerReplayForTest(s, snap, c)
	if slices.ContainsFunc(wrong.reasons, func(r string) bool { return strings.HasPrefix(r, "PowerLoadedWitnessMismatch") }) {
		t.Fatal(wrong.reasons)
	}
}

func TestSchedulerRoutingSharesUIDCreditsAndSortsPhysicalIDs(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	d := snap.Workloads[0]
	newer := *d
	newer.Generation++
	slow := snap.Instances[0]
	slow.ID = "z"
	slow.Profile.Batches[0] = schedulerTestBatchProfile(slow.Profile.Batches[0], []float64{float64(20 * time.Millisecond)})
	fast := schedulerTestCPU(slow)
	fast.ID = "a"
	fast.Profile.Batches = append([]BatchProfile(nil), fast.Profile.Batches...)
	fast.Profile.Batches[0] = schedulerTestBatchProfile(fast.Profile.Batches[0], []float64{float64(5 * time.Millisecond)})
	snap.Instances = []SchedulerInstance{slow, fast}
	snap.Workloads = append(snap.Workloads, &newer)
	snap.Outstanding = []SchedulerRequest{{ID: "first", QueueOrder: 0, Definition: d, ReceivedAt: snap.At, Phase: "pending"}, {ID: "second", QueueOrder: 1, Definition: &newer, ReceivedAt: snap.At, Phase: "pending"}, {ID: "third", QueueOrder: 2, Definition: d, ReceivedAt: snap.At, Phase: "pending"}}
	result := schedulerReplayForTest(s, snap, SchedulerCandidate{Keep: true, Nodes: snap.Nodes, Instances: snap.Instances})
	if len(result.reasons) > 0 || !reflect.DeepEqual(result.samples[newer.Identity()], []float64{float64(20 * time.Millisecond)}) || !reflect.DeepEqual(result.samples[d.Identity()], []float64{float64(5 * time.Millisecond), float64(10 * time.Millisecond)}) {
		t.Fatalf("UID credit must cross SLO versions and tie must choose physical a: %+v", result)
	}
}

func TestSchedulerNativeQueueOrderSurvivesReceiptOrder(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	d := snap.Workloads[0]
	later := *d
	later.Generation++
	snap.Workloads = append(snap.Workloads, &later)
	snap.Outstanding = []SchedulerRequest{{ID: "later-queue", QueueOrder: 1, Definition: &later, ReceivedAt: snap.At.Add(-time.Millisecond), Phase: "queued", Instance: "i1"}, {ID: "first-queue", QueueOrder: 0, Definition: d, ReceivedAt: snap.At, Phase: "queued", Instance: "i1"}}
	zero := 0.0
	for j := range snap.Outstanding {
		snap.Outstanding[j].NativeSenderElapsedMS = &zero
	}
	result := schedulerReplayForTest(s, snap, SchedulerCandidate{Keep: true, Nodes: snap.Nodes, Instances: snap.Instances})
	if len(result.reasons) > 0 || !reflect.DeepEqual(result.samples[d.Identity()], []float64{float64(10 * time.Millisecond)}) || !reflect.DeepEqual(result.samples[later.Identity()], []float64{float64(20 * time.Millisecond)}) {
		t.Fatalf("actual actor queue order must survive capture sort: %+v", result)
	}
}

func TestSchedulerExpiredLifetimesDoNotBecomeCheapSuccessfulSamples(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	d := snap.Workloads[0]
	life := 5 * time.Millisecond
	snap.Outstanding = []SchedulerRequest{{ID: "first", QueueOrder: 0, RemainingLifetime: &life, Definition: d, ReceivedAt: snap.At, Phase: "queued", Instance: "i1"}, {ID: "second", QueueOrder: 1, RemainingLifetime: &life, Definition: d, ReceivedAt: snap.At, Phase: "queued", Instance: "i1"}}
	zero := 0.0
	for j := range snap.Outstanding {
		snap.Outstanding[j].NativeSenderElapsedMS = &zero
	}
	keep := schedulerKeepForTest(t, s, snap)
	e := schedulerRequireEstimate(t, keep, d.UID)
	if keep.Status != SchedulerStatusOverload || e.ExpectedNanos != nil || e.Samples != 0 || e.PredictedOutcomes["timeout"] != 2 || math.Abs(*keep.ExpectedJoules-2.2) > 1e-9 {
		t.Fatalf("expired running work stays physical; queued expires; no successful fake zero percentile: %+v", keep)
	}
	snap.Outstanding = nil
	snap.Arrivals = []SchedulerArrival{{ID: "trace", At: snap.At.Add(-s.ObservationWindow), Definition: d, Compute: true, Lifetime: life}}
	// Only the executor judges deadlines: a request whose 5 ms lifetime cannot
	// contain its 10 ms service ends as a timeout at its lifetime, never as an
	// on-time result or a service-time sample, whatever its policy.
	for _, policy := range []AdmissionPolicy{AdmissionPolicyReject, AdmissionPolicyDelay} {
		d.Admission.Policy = policy
		pe := schedulerRequireEstimate(t, schedulerKeepForTest(t, s, snap), d.UID)
		if pe.PredictedOutcomes[schedulerOutcomeTimeout] != 1 || pe.PredictedOutcomes[schedulerOutcomeOnTime] != 0 || pe.Samples != 0 {
			t.Fatalf("%s: lifetime-infeasible request became a success or sample: %+v", policy, pe)
		}
	}
	snap.Arrivals[0].Lifetime = 0
	// 15 ms admits one 10 ms request; its 10 ms return makes it late.
	d.SLO.TargetLatency = 15 * time.Millisecond
	s.CompletionMarginMS = 10
	d.Admission.Policy = AdmissionPolicyDelay
	unlimited := schedulerKeepForTest(t, s, snap)
	ue := schedulerRequireEstimate(t, unlimited, d.UID)
	if unlimited.Status != SchedulerStatusOverload || ue.ExpectedNanos == nil || ue.Samples != 1 || ue.PredictedOutcomes["timeout"] != 0 {
		t.Fatalf("SLO is never a request lifetime: %+v", unlimited)
	}
}

func TestSchedulerFiniteHorizonEnergyClipsExecutionAndOperation(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	d := snap.Workloads[0]
	for j := 0; j < 3; j++ {
		snap.Arrivals = append(snap.Arrivals, SchedulerArrival{ID: strings.Repeat("x", j+1), At: snap.At.Add(-s.ObservationWindow + 95*time.Millisecond), Definition: d, Accepted: true})
	}
	keep := schedulerKeepForTest(t, s, snap)
	e := schedulerRequireEstimate(t, keep, d.UID)
	if joules := *keep.ExpectedJoules; math.Abs(joules-1.7) > 1e-9 || e.ExpectedNanos == nil || *e.ExpectedNanos != float64(30*time.Millisecond) {
		t.Fatalf("only half first batch overlaps H; later SLO completions still included: %+v", keep)
	}
	snap.Arrivals = nil
	s.ComparisonPeriod = time.Millisecond
	zeroSender := 0.0
	snap.Outstanding = []SchedulerRequest{{ID: phaseRunning, Definition: d, ReceivedAt: snap.At.Add(-7 * time.Millisecond), Elapsed: 7 * time.Millisecond, RunningElapsed: 7 * time.Millisecond, Phase: phaseRunning, Instance: "i1", BatchID: "actual"}}
	snap.Outstanding[0].NativeSenderElapsedMS = &zeroSender
	if joules := *schedulerKeepForTest(t, s, snap).ExpectedJoules; math.Abs(joules-0.112) > 1e-9 {
		t.Fatalf("running execution overlap is 1/10 batch plus 1ms baseline: %g", joules)
	}
	snap.Outstanding = nil
	s.ComparisonPeriod = 5 * time.Millisecond
	target := snap.Instances[0]
	target.ID = schedulerTestNewInstance
	snap.Instances = nil
	snap.Costs = []OperationCost{{ID: schedulerActionPrepare, Node: target.Node, Kind: schedulerActionPrepare, From: "unloaded", To: SchedulerInstanceState(target), PowerMode: "fixed", Trials: []OperationTrial{{Duration: 20 * time.Millisecond, Joules: 4}}, EnergyScope: "whole-wall", Meter: "wall-n1", Scope: schedulerNodeWallScope, Reference: evidencestore.ObjectIdentity{Store: "raw", Key: schedulerActionPrepare, Size: 1}}}
	c := SchedulerCandidate{Nodes: snap.Nodes, Instances: []SchedulerInstance{target}, Actions: []Action{{ID: schedulerActionPrepare, Kind: schedulerActionPrepare, Node: target.Node, Instance: target.ID, From: "unloaded", To: SchedulerInstanceState(target), CostID: schedulerActionPrepare}}}
	result := schedulerReplayForTest(s, snap, c)
	if len(result.reasons) > 0 || math.Abs(result.energy-1) > 1e-9 {
		t.Fatalf("partial operation replaces wall baseline over H: %+v", result)
	}
}

func TestSchedulerTerminalPrepareDoesNotReuseAbsentEffect(t *testing.T) {
	_, snap := schedulerFixture()
	target := snap.Instances[0]
	target.ID = "reusable-slot"
	snap.Instances = nil
	c := SchedulerCandidate{Nodes: snap.Nodes, Instances: []SchedulerInstance{target}}
	initial := schedulerPlan(schedulerEstimateSettingsForTest(), snap, c)
	var old Action
	for _, a := range initial {
		if a.Kind == schedulerActionPrepare {
			old = a
		}
	}
	if old.ID == "" {
		t.Fatal("missing prepare")
	}
	old.Status = schedulerActionComplete
	snap.Actions = []Action{old, {ID: "removed", Kind: schedulerActionRemove, Instance: target.ID, Status: schedulerActionComplete}}
	snap.At = snap.At.Add(time.Second)
	again := schedulerPlan(schedulerEstimateSettingsForTest(), snap, c)
	for _, a := range again {
		if a.Kind == schedulerActionPrepare {
			if a.Status != schedulerActionPlanned || a.ID == old.ID {
				t.Fatalf("absent effect requires fresh executable prepare: %+v", again)
			}
		}
	}
	old.Status = schedulerActionFailed
	snap.Actions = []Action{old}
	retry := schedulerPlan(schedulerEstimateSettingsForTest(), snap, c)
	for _, a := range retry {
		if a.Kind == schedulerActionPrepare && (a.Status != schedulerActionPlanned || a.ID == old.ID) {
			t.Fatalf("failed prepare must not poison retry: %+v", retry)
		}
	}
	old.Status, old.Elapsed = phaseRunning, time.Millisecond
	snap.Actions = []Action{old}
	c.Routing = map[string]map[string]int32{"w1": {target.ID: 1}}
	c.Actions = initial
	reserveTargetForTest(&snap, &c)
	independent := schedulerPlan(schedulerEstimateSettingsForTest(), snap, c)
	if slices.ContainsFunc(independent, func(a Action) bool { return a.Kind == schedulerActionPrepare }) {
		t.Fatalf("new plan duplicated the owner's preparation: %+v", independent)
	}
	if snap.Actions[0].ID != old.ID || snap.Actions[0].Elapsed != old.Elapsed || snap.Actions[0].Status != phaseRunning {
		t.Fatal("independent planning changed the actual running receipt")
	}
}

func TestSchedulerCurrentBatchPolicyUsesFrozenNativeSenderContext(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	a := snap.Workloads[0]
	b := *a
	b.Generation++
	snap.Workloads = append(snap.Workloads, &b)
	zero, forty := 0.0, 40.0
	native := float64(10 * time.Millisecond)
	snap.Outstanding = []SchedulerRequest{{ID: "a", Definition: a, ReceivedAt: snap.At.Add(-80 * time.Millisecond), Elapsed: 80 * time.Millisecond, QueueAge: 10 * time.Millisecond, QueueOrder: 0, Phase: "queued", Instance: "i1", NativeSenderElapsedMS: &zero, NativeElapsedNanos: &native, CompletionMarginMS: &zero}, {ID: "b", Definition: &b, ReceivedAt: snap.At.Add(-50 * time.Millisecond), Elapsed: 50 * time.Millisecond, QueueOrder: 1, Phase: "queued", Instance: "i1", NativeSenderElapsedMS: &forty, NativeElapsedNanos: &native, CompletionMarginMS: &zero}}
	keep := schedulerKeepForTest(t, s, snap)
	ae := schedulerRequireEstimate(t, keep, a.Identity())
	be := schedulerRequireEstimate(t, keep, b.Identity())
	if ae.ExpectedNanos == nil || be.ExpectedNanos == nil || *ae.ExpectedNanos != float64(30*time.Millisecond) || *be.ExpectedNanos != float64(60*time.Millisecond) {
		t.Fatalf("actor policy uses real sender context, not reconstructed total age: %+v", keep)
	}
	snap.Outstanding[0].NativeSenderElapsedMS = nil
	schedulerRequireReason(t, schedulerKeepForTest(t, s, snap).Reasons, "MissingNativeSenderContext")
}

func TestSchedulerDerivedBaselinePreservesMeasuredSignedIdleDelta(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	snap.Instances[0].Profile.Power = schedulerTestPower(13)
	other := schedulerTestCPU(snap.Instances[0])
	other.ID = schedulerTestOther
	other.Profile.Power = schedulerTestPower(9)
	snap.Instances = append(snap.Instances, other)
	keep := SchedulerCandidate{Keep: true, Nodes: snap.Nodes, Instances: snap.Instances}
	// 10 + (13-10) + (9-10) = 12 W: the negative delta survives because the
	// reconstructed total stays above the unloaded floor.
	if joules := schedulerReplayForTest(s, snap, keep).energy; math.Abs(joules-1.2) > 1e-9 {
		t.Fatalf("derived unloaded + measured signed loaded-idle delta must retain exact subtraction: %g", joules)
	}
	snap.Instances[0].Profile.Power = schedulerTestPower(1)
	snap.Instances[1].Profile.Power = schedulerTestPower(1)
	result := schedulerReplayForTest(s, snap, keep)
	if len(result.reasons) != 0 || math.Abs(result.energy-1) > 1e-9 {
		t.Fatalf("negative reconstruction must use the measured 10 W node baseline: %+v", result)
	}
}

func TestSchedulerEnergyOverflowRemainsUnknownNotJSONInfinity(t *testing.T) {
	s, snap := schedulerFixture()
	s.AutonomousWorkloads = nil
	d := snap.Workloads[0]
	snap.Instances[0].Profile.Batches[0].InputSlopeJoules = schedulerTestSlope(math.MaxFloat64)
	snap.Arrivals = []SchedulerArrival{{ID: "one", At: snap.At.Add(-s.ObservationWindow), Definition: d, Compute: true}, {ID: "two", At: snap.At.Add(-s.ObservationWindow + time.Millisecond), Definition: d, Compute: true}}
	result := schedulerReplayForTest(s, snap, SchedulerCandidate{Keep: true, Nodes: snap.Nodes, Instances: snap.Instances})
	schedulerRequireReason(t, result.reasons, "ExpectedEnergyOutsidePhysicalNumericalRange")
}

func TestSchedulerWithoutCompletionObservationsIsNotPending(t *testing.T) {
	for _, margin := range []float64{0, 5} {
		s, snap := schedulerFixture()
		s.CompletionMarginMS = margin
		keep := schedulerKeepForTest(t, s, snap)
		if keep.Status == schedulerStatusPending || keep.ExpectedJoules == nil {
			t.Fatalf("margin %g without completion observations must stay evaluable: %+v", margin, keep)
		}
	}
}

func TestSchedulerQuarantinedUnusedNodeDoesNotBlockKnownCPU(t *testing.T) {
	settings, snapshot := schedulerFixture()
	settings.AutonomousWorkloads = nil
	snapshot.Options = nil
	quarantined := snapshot.Nodes[0]
	quarantined.Node = NodeReference{Name: "quarantined-gpu", UID: "gpu-node"}
	quarantined.Ready, quarantined.Reasons = false, []string{NodePlacementBudgetUnavailable}
	snapshot.Nodes = append(snapshot.Nodes, quarantined)
	baseline := snapshot.Baselines[0]
	baseline.ID, baseline.Node, baseline.Meter, baseline.Watts = "gpu-idle", quarantined.Node, "wall-gpu-node", 20
	baseline.Reference.Key = baseline.ID
	snapshot.Baselines = append(snapshot.Baselines, baseline)
	known := schedulerKeepForTest(t, settings, snapshot)
	if known.Status == schedulerStatusPending || known.ExpectedJoules == nil || math.Abs(*known.ExpectedJoules-3.2) > 1e-9 {
		t.Fatalf("unused quarantined node blocked known CPU or lost whole-POOL energy: %+v", known)
	}
	if known.Nodes[1].Ready || len(known.Nodes[1].Reasons) == 0 {
		t.Fatal("evaluation hid the quarantined Node's actual eligibility")
	}
	instance := snapshot.Instances[0]
	profile := *instance.Profile
	profile.ID, profile.NodeName, profile.Condition.NodeUID = "gpu-node-profile", quarantined.Node.Name, quarantined.Node.UID
	instance.Node, instance.Profile, instance.IdleMeter = quarantined.Node, &profile, baseline.Meter
	snapshot.Instances[0] = instance
	selected := schedulerKeepForTest(t, settings, snapshot)
	if selected.Status != schedulerStatusPending || selected.ExpectedJoules != nil {
		t.Fatalf("an instance on the quarantined Node became evaluable: %+v", selected)
	}
}

func TestSchedulerCanceledComputationReturnsContextError(t *testing.T) {
	settings, snapshot := schedulerFixture()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if decision, err := EvaluateScheduler(ctx, settings, snapshot); !errors.Is(err, context.Canceled) || decision.Target != nil {
		t.Fatalf("canceled evaluation returned decision=%+v err=%v", decision, err)
	}
}

func reserveTargetForTest(snapshot *SchedulerSnapshot, target *SchedulerCandidate) {
	reservation := SchedulerReservation{Owner: target.ID, Target: target}
	for uid := range target.Routing {
		reservation.WorkloadUIDs = append(reservation.WorkloadUIDs, uid)
	}
	for _, instance := range append(slices.Clone(snapshot.Instances), target.Instances...) {
		if slices.Contains(reservation.WorkloadUIDs, instance.WorkloadUID) || slices.Contains(reservation.WorkloadUIDs, instance.OwnerWorkloadUID) {
			reservation.Nodes = append(reservation.Nodes, instance.Node)
			reservation.Instances = append(reservation.Instances, instance.ID)
		}
	}
	for _, action := range target.Actions {
		if action.Node.UID != "" {
			reservation.Nodes = append(reservation.Nodes, action.Node)
		}
	}
	snapshot.Reservations = append(snapshot.Reservations, reservation)
}

// Each law is one 95th-percentile window (59 records) at its gap, so a query
// at that gap reads exactly its service and any other gap reads its nearest law.
func TestReplayChoosesActualServiceAtNativeIdleAge(t *testing.T) {
	busy, idle := int64(0), int64(120*time.Millisecond)
	for _, tc := range []struct {
		name string
		gap  *int64
		want time.Duration
	}{
		{name: "busy", gap: &busy, want: 2 * time.Millisecond},
		{name: "long idle", gap: &idle, want: 20 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, snapshot := schedulerFixture()
			settings.AutonomousWorkloads = nil
			settings.DefaultDispatchOccupancyNanos = 0
			d := snapshot.Workloads[0]
			d.SLO.TargetLatency = time.Second
			b := &snapshot.Instances[0].Profile.Batches[0]
			*b = schedulerTestPairedBatch(*b, schedulerTestGapLaws([2]int64{0, int64(2 * time.Millisecond)}, [2]int64{int64(100 * time.Millisecond), int64(20 * time.Millisecond)}))
			snapshot.Instances[0].LastServiceEndAgeNanos = tc.gap
			zero := 0.0
			snapshot.Outstanding = []SchedulerRequest{{ID: "query", Definition: d, ReceivedAt: snapshot.At, Phase: phaseQueued, Instance: "i1", NativeSenderElapsedMS: &zero}}
			got := schedulerKeepForTest(t, settings, snapshot)
			estimate := schedulerRequireEstimate(t, got, d.UID)
			if estimate.ExpectedNanos == nil || *estimate.ExpectedNanos != float64(tc.want) {
				t.Fatalf("idle age must select an actual S without adding G to latency: %+v reasons=%v", estimate, got.Reasons)
			}
			if got.ConditionalService == nil || got.ConditionalService.MinimumRecordCount != 59 {
				t.Fatalf("conditional support not retained: %+v", got)
			}
			if tc.name == "long idle" && (got.ConditionalService.MaximumDistanceNanos != int64(20*time.Millisecond) || got.ConditionalService.OutsideSupportQueries == 0) {
				t.Fatalf("endpoint extrapolation was concealed: %+v", got.ConditionalService)
			}
		})
	}
}

// schedulerTestGapLaws gives each {gap, service} law one 95th-percentile
// window: 59 records of that service at that gap.
func schedulerTestGapLaws(laws ...[2]int64) []firstfloor.ServiceSample {
	samples := make([]firstfloor.ServiceSample, 0, 59*len(laws))
	for _, law := range laws {
		for range 59 {
			samples = append(samples, firstfloor.ServiceSample{ServiceDurationNanos: law[1], PrecedingIdleNanos: &law[0], TrialID: "physical-a"})
		}
	}
	return samples
}

// A ready actor was warmed, so a ready instance without an idle age is a
// visible reason, never a planner-chosen gap or a silent drop.
func TestSchedulerReadyInstanceWithoutIdleAgeIsUnknown(t *testing.T) {
	settings, snapshot := schedulerFixture()
	snapshot.Instances[0].LastServiceEndAgeNanos = nil
	schedulerRequireReason(t, schedulerKeepForTest(t, settings, snapshot).Reasons, "UnknownNativeServiceEnd:i1")
}

func TestReplayNextGapStartsAtNativeFinishNotOccupancyOrReturn(t *testing.T) {
	settings, snapshot := schedulerFixture()
	settings.AutonomousWorkloads = nil
	settings.CompletionMarginMS = 200
	d := snapshot.Workloads[0]
	d.SLO.TargetLatency = time.Second
	busy, occupancyGap := int64(0), int64(30*time.Millisecond)
	b := &snapshot.Instances[0].Profile.Batches[0]
	*b = schedulerTestPairedBatch(*b, schedulerTestGapLaws([2]int64{busy, int64(2 * time.Millisecond)}, [2]int64{occupancyGap, int64(20 * time.Millisecond)}))
	snapshot.Instances[0].LastServiceEndAgeNanos = &busy
	b.DispatchOccupancyNanos = []float64{float64(occupancyGap)}
	zero := 0.0
	for _, id := range []string{"first", "second"} {
		snapshot.Outstanding = append(snapshot.Outstanding, SchedulerRequest{ID: id, Definition: d, ReceivedAt: snapshot.At, Phase: phaseQueued, Instance: "i1", NativeSenderElapsedMS: &zero})
	}
	got := schedulerKeepForTest(t, settings, snapshot)
	estimate := schedulerRequireEstimate(t, got, d.UID)
	if estimate.ExpectedNanos == nil || *estimate.ExpectedNanos != float64(282*time.Millisecond) {
		t.Fatalf("next native gap included path return or lost retained occupancy: %+v reasons=%v", estimate, got.Reasons)
	}
}
