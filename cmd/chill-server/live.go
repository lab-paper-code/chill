package main

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	servingops "github.com/lab-paper-code/chill/internal/serving/operations"

	"github.com/lab-paper-code/chill/internal/metricobserver"
	"github.com/lab-paper-code/chill/internal/serving"
	"github.com/lab-paper-code/chill/internal/serving/httpapi"
	"github.com/lab-paper-code/chill/internal/serving/live"
	"github.com/lab-paper-code/chill/internal/serving/management"
	"github.com/lab-paper-code/chill/internal/serving/observation"
	ctrl "sigs.k8s.io/controller-runtime"
)

// livePublisher projects admitted callback arguments, not durable-write receipts.
// It never polls REST or rereads the controller from a decision/action callback.
type livePublisher struct {
	hub             *live.Hub
	metrics         *live.Metrics
	mu              sync.Mutex
	registered      map[string]live.Workload
	autonomous      []string
	instances       map[string]bool
	actions         []live.Action
	meters, active  []string
	powerKnown      bool
	changed         chan struct{}
	recordResources func(time.Time) error
	wg              sync.WaitGroup
}

func newLivePublisher(ctx context.Context, queueLength, queueOldestEnqueued *atomic.Int64) *livePublisher {
	now := time.Now().UTC()
	h := live.New(now)
	p := &livePublisher{
		hub: h, metrics: live.NewMetrics(h, now, queueLength, queueOldestEnqueued), registered: map[string]live.Workload{},
		instances: map[string]bool{}, changed: make(chan struct{}, 1),
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		if err := h.Run(ctx, p.metrics); err != nil && ctx.Err() == nil {
			ctrl.Log.Error(err, "run live channel")
		}
	}()
	return p
}

func liveAt(at time.Time) string                    { return at.UTC().Format(time.RFC3339Nano) }
func liveNode(n serving.NodeReference) live.NodeRef { return live.NodeRef{UID: n.UID, Name: n.Name} }
func (p *livePublisher) publish(at time.Time, delta live.Delta, event *live.Event) {
	if err := p.hub.Publish(at, delta, event); err != nil {
		ctrl.Log.Error(err, "publish recorded live projection")
	}
}
func (p *livePublisher) changedRuntime() {
	select {
	case p.changed <- struct{}{}:
	default:
	}
}
func (p *livePublisher) wait() { p.wg.Wait() }

func (p *livePublisher) startRuntime(ctx context.Context, runtime *serving.Runtime) {
	p.runtime(runtime)
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		dirty := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-p.changed:
				dirty = true
			case at := <-ticker.C:
				if p.recordResources != nil {
					if err := p.recordResources(at.UTC()); err != nil {
						ctrl.Log.Error(err, "record server resource observations")
					}
				}
				if dirty {
					p.runtime(runtime)
					dirty = false
				}
			}
		}
	}()
}

func (p *livePublisher) workload(view management.WorkloadView, removed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := view.Desired
	uid := string(w.UID)
	if removed {
		delete(p.registered, uid)
	} else {
		row := live.Workload{UID: uid, Name: w.Name, Model: w.Spec.ModelRef.Name,
			SLO:       live.SLO{Percentile: w.Spec.SLO.Percentile, TargetLatencyNanos: int64(w.Spec.SLO.TargetLatency.Duration)},
			Readiness: live.Readiness{Reason: view.Reason, ObservedAt: liveAt(view.ObservedAt)}}
		if view.Applied != nil {
			row = liveWorkload(serving.WorkloadState{
				Applied: view.Applied, Admission: view.Admission, Reason: view.Reason, ObservedAt: view.ObservedAt,
			})
		}
		row.Autonomous = slices.Contains(p.autonomous, uid)
		row.Pending = p.registered[uid].Pending
		p.registered[uid] = row
	}
	rows := p.workloadRows()
	p.publish(time.Now().UTC(), live.Delta{Workloads: &rows}, nil)
}
func liveWorkload(state serving.WorkloadState) live.Workload {
	d := state.Applied
	id := d.Identity()
	return live.Workload{UID: d.UID, Name: d.Name, Model: d.Model.Name, DefinitionID: &id,
		SLO:       live.SLO{Percentile: d.SLO.Percentile, TargetLatencyNanos: int64(d.SLO.TargetLatency)},
		Admission: state.Admission, Pending: state.Pending,
		Readiness: live.Readiness{Ready: state.Reason == "Ready", Reason: state.Reason, ObservedAt: liveAt(state.ObservedAt)}}
}
func (p *livePublisher) workloadRows() []live.Workload {
	rows := make([]live.Workload, 0, len(p.registered))
	for _, row := range p.registered {
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b live.Workload) int { return strings.Compare(a.UID, b.UID) })
	p.metrics.SetWorkloads(rows, time.Now().UTC())
	return rows
}
func (p *livePublisher) runtime(runtime *serving.Runtime) {
	states, physical, routing := runtime.Current()
	p.runtimeProjection(states, physical, routing)
}

func (p *livePublisher) runtimeProjection(
	states []serving.WorkloadState, physical []serving.InstanceState, routing map[string]map[string]int32,
) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, state := range states {
		row := liveWorkload(state)
		row.Autonomous = slices.Contains(p.autonomous, row.UID)
		p.registered[row.UID] = row
	}
	rows := make([]live.Instance, 0, len(physical))
	present := map[string]bool{}
	active := map[string]bool{}
	routable := make(map[string]map[string]bool, len(physical))
	for _, i := range physical {
		if i.OwnerWorkloadUID != "" || len(i.Workloads) > 0 {
			active[i.Node.UID] = true
		}
		// A Pod without a container identity is not an executable instance yet;
		// its Node still counts as active.
		if i.ID == "" {
			continue
		}
		present[i.ID] = true
		routable[i.ID] = i.Routable
		rows = append(rows, live.Instance{
			ID: i.ID, Node: liveNode(i.Node), OwnerWorkloadUID: i.OwnerWorkloadUID,
			ProfileID: i.Profile, Ready: i.Ready, Stopped: i.Stopped,
			Routable: i.Routable, Running: i.Running,
			Waiting: i.Waiting, ObservedAt: liveAt(i.ObservedAt)})
	}
	removed := &live.Removed{}
	for id := range p.instances {
		if !present[id] {
			removed.Instances = append(removed.Instances, id)
		}
	}
	p.instances = present
	slices.Sort(removed.Instances)
	slices.SortFunc(rows, func(a, b live.Instance) int { return strings.Compare(a.ID, b.ID) })
	p.active = p.active[:0]
	for uid := range active {
		p.active = append(p.active, uid)
	}
	p.metrics.SetPowerScope(p.meters, p.active, p.powerKnown)
	routes := live.Routing{}
	for uid, weights := range routing {
		routes[uid] = map[string]float64{}
		for id, weight := range weights {
			if routable[id][uid] {
				routes[uid][id] = float64(weight)
			}
		}
	}
	workloads := p.workloadRows()
	p.publish(time.Now().UTC(), live.Delta{
		Workloads: &workloads, Instances: &rows, Routing: &routes, Removed: removed,
	}, nil)
}
func (p *livePublisher) decision(d serving.SchedulerDecision, snapshot serving.SchedulerSnapshot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.autonomous = slices.Clone(d.Settings.AutonomousWorkloads)
	p.metrics.SetSLOWindow(d.Settings.ObservationWindow)
	for uid, row := range p.registered {
		row.Autonomous = slices.Contains(p.autonomous, uid)
		p.registered[uid] = row
	}
	nodes := make([]live.Node, 0, len(snapshot.Nodes))
	for _, n := range snapshot.Nodes {
		at := liveAt(n.ObservedAt)
		nodes = append(nodes, live.Node{UID: n.Node.UID, Name: n.Node.Name, PowerMode: n.PowerMode,
			Ready: n.Ready, Measurement: n.Measurement, Reasons: n.Reasons, ObservedAt: &at})
	}
	slices.SortFunc(nodes, func(a, b live.Node) int { return strings.Compare(a.UID, b.UID) })
	reservations := make([]live.Reservation, 0, len(snapshot.Reservations))
	for _, r := range snapshot.Reservations {
		nodes := make([]live.NodeRef, 0, len(r.Nodes))
		for _, n := range r.Nodes {
			nodes = append(nodes, liveNode(n))
		}
		reservations = append(reservations, live.Reservation{Owner: r.Owner, Nodes: nodes,
			WorkloadUIDs: r.WorkloadUIDs, PodUIDs: r.PodUIDs, Instances: r.Instances,
			Reason: r.Reason, Explanation: liveReservationExplanation(r)})
	}
	slices.SortFunc(reservations, func(a, b live.Reservation) int { return strings.Compare(a.Owner, b.Owner) })
	decision := &live.Decision{At: liveAt(d.At), State: d.Status, Reason: strings.Join(d.Reasons, "; "),
		Explanation: liveDecisionExplanation(d)}
	workloads := p.workloadRows()
	p.publish(d.At, live.Delta{Workloads: &workloads, Nodes: &nodes, Reservations: &reservations,
		Decision: &decision}, &live.Event{Kind: "decision", Decision: decision})
}

func liveReasonExplanation(reason string) string {
	code, _, _ := strings.Cut(reason, ":")
	switch code {
	case "ReservedScope":
		return "이전 변경이 자원을 예약하고 있어 해당 서비스의 새 변경은 선택하지 않아요."
	case "PartialObservationWindow":
		return "유입 관측 시간이 아직 부족해 다음 관측을 기다려요."
	case "BootstrapCapacityPending", "CapacityPending":
		return "서비스 처리 용량 계산을 기다려요."
	case "NoPlanMeetsSLO", "EvaluatedCandidatesExceedSLOWithinReportedSearchBounds":
		return "검토한 구성으로는 서비스 응답 목표를 충족하지 못해요."
	case "MissingOperationCost":
		return "변경 소요 시간과 전력 근거가 없어 해당 변경을 선택하지 않아요."
	case "LoadUnchangedSinceDecided":
		return "지금 구성이 목표를 지키고 부하가 그대로여서 탐색 없이 유지해요."
	case "EnergyDecisionWaits":
		return "지금 구성이 목표를 지켜요. 절감 판단은 변경이 끝나고 부하가 충분히 관측된 뒤에 해요."
	case "ReplacementUnpaid":
		return "교체에 든 비용을 회수하지 못해 현재 인스턴스를 유지해요."
	case "TransitionGainWithinUncertainty":
		return "예상 절감량이 오차 범위 안이어서 현재 구성을 유지해요."
	case "IdleInstanceRemoved":
		return "관측 기간 동안 요청이 배분되지 않은 인스턴스를 정리해요."
	case "ObservedOperationExecutionError", "PreparationFailed":
		return "변경 실행 오류가 기록되어 확인이 필요해요."
	default:
		return "제공된 사유: " + reason
	}
}

func liveDecisionExplanation(d serving.SchedulerDecision) string {
	parts := make([]string, 0, len(d.Reasons)+1)
	switch d.Status {
	case serving.SchedulerStatusKeep:
		parts = append(parts, "이번 판단에서는 새 변경을 선택하지 않았어요. 이전에 시작한 변경은 계속될 수 있어요.")
	case "Pending":
		parts = append(parts, "운영 판단에 필요한 관측을 기다려요.")
	case "Overload":
		parts = append(parts, "예상 부하가 서비스 응답 목표를 넘어 확인이 필요해요.")
	default:
		parts = append(parts, "최근 판단 상태: "+d.Status+".")
	}
	for _, reason := range d.Reasons {
		explanation := liveReasonExplanation(reason)
		if !slices.Contains(parts, explanation) {
			parts = append(parts, explanation)
		}
	}
	return strings.Join(parts, " ")
}

func liveReservationExplanation(r serving.SchedulerReservation) string {
	explanation := "이전 변경이 장치와 서비스 자원을 예약하고 있어요. 실행과 자원 반환 확인이 끝날 때까지 다른 변경에서 사용하지 않아요."
	if r.Reason != "" {
		explanation += " " + liveReasonExplanation(r.Reason)
	}
	return explanation
}
func (p *livePublisher) action(action observation.SchedulerActionObservation, recordedAt time.Time) {
	event, err := httpapi.ProjectAction(action)
	if err != nil {
		ctrl.Log.Error(err, "project recorded live action")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	a := event.Action
	index := slices.IndexFunc(p.actions, func(old live.Action) bool { return old.Key() == a.Key() })
	if index < 0 {
		p.actions = append(p.actions, a)
	} else {
		p.actions[index] = a
	}
	removed := &live.Removed{}
	// ponytail: 100 recent action summaries; the durable REST stream owns history.
	if len(p.actions) > 100 {
		removed.Actions = []string{p.actions[0].Key()}
		p.actions = slices.Clone(p.actions[1:])
	}
	rows := []live.Action{a}
	p.publish(recordedAt, live.Delta{Actions: &rows, Removed: removed}, &live.Event{Kind: "action", Action: event})
}
func (p *livePublisher) request(event serving.RequestEvent) {
	if event.WorkloadUID == "" {
		return // Unknown names have no Workload UID cohort.
	}
	switch event.Kind {
	case "received":
		p.metrics.Received(event.WorkloadUID, event.At)
	case "response_finished":
		latency := time.Duration(event.ElapsedNanos)
		var measured *time.Duration
		if event.ElapsedNanos >= 0 {
			measured = &latency
		}
		var slo time.Duration
		if event.SLO != nil {
			slo = event.SLO.TargetLatency
		}
		p.metrics.Finished(event.WorkloadUID, event.At, event.Outcome == "completed", measured, slo)
	}
}
func (p *livePublisher) powerScope(meters []servingops.MeterDeclaration, enabled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.meters = nil
	for _, meter := range meters {
		if !slices.Contains(p.meters, meter.Node.UID) {
			p.meters = append(p.meters, meter.Node.UID)
		}
	}
	p.powerKnown = enabled && len(meters) > 0
	p.metrics.SetPowerScope(p.meters, p.active, p.powerKnown)
}

type livePowerSource struct {
	metricobserver.Source
	metrics *live.Metrics
	nodeUID string
}

func (s livePowerSource) ReadMetrics(ctx context.Context) (metricobserver.Reading, error) {
	reading, err := s.Source.ReadMetrics(ctx)
	var watts *float64
	if err == nil {
		watts = &reading.Watts
	}
	s.metrics.Power(s.nodeUID, time.Now().UTC(), watts)
	return reading, err
}
