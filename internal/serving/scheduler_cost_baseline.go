package serving

func (s *schedulerReplayState) defaultOperation(a *schedulerReplayAction, reason string) *OperationCost {
	value := s.settings.DefaultOperationCost[a.action.Kind]
	if !schedulerFinite(value.Seconds) || value.Seconds <= 0 || !schedulerFinite(value.Joules) || value.Joules < 0 {
		s.out.reasons = appendUnique(s.out.reasons, "InvalidDefaultOperationCost:"+a.action.Kind)
		return nil
	}
	a.action.CostID = ""
	a.action.CostProvenance = &OperationCostProvenance{Source: operationSourceDefault, Value: &value}
	s.out.assumptions = appendUnique(s.out.assumptions, "configured default whole-wall operation cost: "+reason)
	return actionDefaultCost(a.action)
}

func schedulerValidHalfWidth(value float64) bool {
	return schedulerFinite(value) && value >= 0
}

func selectIdleMeasurements(baselines []NodeBaseline, node SchedulerNode, state []string, meter string, identities, classes map[string]string) (unloaded, selected *NodeBaseline, selectedRank int) {
	selectedRank = 3
	for j := range baselines {
		b := &baselines[j]
		if b.Scope != schedulerNodeWallScope || b.Meter == "" || !schedulerFinite(b.Watts) || b.Watts < 0 || !schedulerValidHalfWidth(b.WattsUncertainty) || b.ID == "" || b.Reference.Validate() != nil {
			continue
		}
		class := b.DeviceClass
		if class == "" {
			class = classes[b.Node.UID]
		}
		rank := measurementRank(b.Node.UID, class, node.Node.UID, classes[node.Node.UID],
			b.PowerMode == node.PowerMode && (meter == "" || b.Meter == meter) && measurementEqualState(b.State, state, identities))
		if rank < 3 && (selected == nil || measurementPreferred(rank, b.MeasuredAt, b.ID, selectedRank, selected.MeasuredAt, selected.ID)) {
			selected, selectedRank = b, rank
		}
		if b.Node.UID == node.Node.UID && b.PowerMode == node.PowerMode && len(b.State) == 0 &&
			(unloaded == nil || measurementPreferred(0, b.MeasuredAt, b.ID, 0, unloaded.MeasuredAt, unloaded.ID)) {
			unloaded = b
		}
	}
	return unloaded, selected, selectedRank
}

// schedulerBaseline is the idle watts of a node state, for keep and for every
// plan phase alike. A node with instances loaded draws no less than the same
// node and power mode unloaded, so a lower loaded value is drift between
// measurements: the unloaded baseline is its floor. Only the watts change:
// the replaced value keeps its source, meter and uncertainty reference, so
// the bound stays that of the measured value, and the unloaded row is named
// after its references.
func schedulerBaseline(settings SchedulerSettings, baselines []NodeBaseline, node SchedulerNode, instances []SchedulerInstance, options []SchedulerOption) (float64, string, IdlePowerProvenance, []string) {
	unloaded, watts, meter, provenance, assumptions := schedulerMeasuredIdle(settings, baselines, node, instances, options)
	if unloaded == nil || watts >= unloaded.Watts {
		return watts, meter, provenance, assumptions
	}
	provenance.Watts = unloaded.Watts
	provenance.References = appendUnique(provenance.References, unloaded.ID)
	return unloaded.Watts, meter, provenance,
		append(assumptions, "loaded idle measured below the unloaded baseline of the same node and power mode; unloaded baseline used as its floor")
}

func schedulerMeasuredIdle(settings SchedulerSettings, baselines []NodeBaseline, node SchedulerNode, instances []SchedulerInstance, options []SchedulerOption) (*NodeBaseline, float64, string, IdlePowerProvenance, []string) {
	identities := schedulerMeasurementIdentities(SchedulerSnapshot{Baselines: baselines, Instances: instances, Options: options}, nil)
	state := make([]string, 0, len(instances))
	meter := ""
	if len(instances) > 0 {
		meter = instances[0].IdleMeter
	}
	for _, i := range instances {
		state = append(state, schedulerState(i))
	}
	classes := measurementDeviceClasses(SchedulerSnapshot{Instances: instances, Options: options}, nil)
	unloaded, selected, rank := selectIdleMeasurements(baselines, node, state, meter, identities, classes)
	if selected != nil && rank == 0 {
		provenance := IdlePowerProvenance{Source: operationSourceExact, Watts: selected.Watts, References: []string{selected.ID}}
		return unloaded, selected.Watts, selected.Meter, provenance, nil
	}
	if len(instances) == 1 {
		i := instances[0]
		if p := i.Profile; p != nil && p.Condition.NodeUID == node.Node.UID && p.Condition.PowerMode == node.PowerMode &&
			i.IdleMeter != "" && i.IdleScope == schedulerNodeWallScope {
			if idle, ok := profileIdleWatts(p); ok {
				provenance := IdlePowerProvenance{Source: operationSourceExact, Watts: idle, References: []string{p.ID}}
				return unloaded, provenance.Watts, i.IdleMeter, provenance, nil
			}
		}
	}
	if unloaded != nil {
		if provenance, ok := reconstructIdlePower(unloaded, instances, node.PowerMode, options); ok {
			return unloaded, provenance.Watts, unloaded.Meter, provenance,
				[]string{"derived unloaded baseline plus measured per-instance idle increments; coexistence interaction unmeasured"}
		}
	}
	if selected != nil {
		scope := selected.Meter
		if rank == 2 {
			scope = "estimate:" + node.Node.UID + ":" + selected.Meter
		}
		provenance := IdlePowerProvenance{Source: measurementSource(rank), Watts: selected.Watts, References: []string{selected.ID}}
		return unloaded, selected.Watts, scope, provenance,
			[]string{"nearest idle measurement transferred to target cell; not an exact target measurement"}
	}
	fallback := settings.DefaultIdlePower
	watts := fallback.NodeWatts + float64(len(instances))*fallback.PerInstanceWatts
	provenance := IdlePowerProvenance{Source: operationSourceDefault, Watts: watts}
	return unloaded, watts, "default:" + node.Node.UID, provenance,
		[]string{"configured idle-power estimate replaces absent or incompatible baseline measurement; not measured"}
}

func reconstructIdlePower(unloaded *NodeBaseline, instances []SchedulerInstance, mode string, options []SchedulerOption) (IdlePowerProvenance, bool) {
	watts := unloaded.Watts
	sources := []string{unloaded.ID}
	for _, i := range instances {
		effective, ok := schedulerIdleAtMode(i, mode, options)
		p := effective.Profile
		idle, identified := profileIdleWatts(p)
		if !ok || !identified || effective.IdleMeter != unloaded.Meter || effective.IdleScope != schedulerNodeWallScope {
			return IdlePowerProvenance{}, false
		}
		watts += idle - unloaded.Watts
		sources = appendUnique(sources, p.ID)
	}
	if !schedulerFinite(watts) || watts < 0 {
		return IdlePowerProvenance{}, false
	}
	return IdlePowerProvenance{Source: "reconstructed", Watts: watts, References: sources, Reconstructed: true}, true
}

// profileIdleWatts is a profile's settled idle watts with the model loaded,
// when its session identified them.
func profileIdleWatts(p *Profile) (float64, bool) {
	if p == nil || p.Power == nil {
		return 0, false
	}
	idle, ok := p.Power.IdleWatts.Value()
	return idle, ok && schedulerFinite(idle) && idle >= 0
}

func schedulerIdleAtMode(i SchedulerInstance, mode string, options []SchedulerOption) (SchedulerInstance, bool) {
	if i.Profile == nil {
		return i, false
	}
	if i.Profile.Condition.PowerMode == mode {
		return i, true
	}
	cell := MeasurementProfileIdentity(i.Profile)
	var selected *SchedulerInstance
	for index := range options {
		j := &options[index].Instance
		if j.Profile == nil || j.Node.UID != i.Node.UID || j.Profile.Condition.PowerMode != mode || MeasurementProfileIdentity(j.Profile) != cell {
			continue
		}
		if selected == nil || j.Profile.MeasuredAt.After(selected.Profile.MeasuredAt) ||
			j.Profile.MeasuredAt.Equal(selected.Profile.MeasuredAt) && j.Profile.ID < selected.Profile.ID {
			selected = j
		}
	}
	if selected != nil {
		return *selected, true
	}
	return i, false
}
