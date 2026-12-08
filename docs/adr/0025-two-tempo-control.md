# Current-Demand Control and a Fixed Energy Comparison Period

## Status

Accepted

## Decision

Use one planner that judges the running configuration (keep) each control cycle. It compares allocation, expansion, reduction, replacement and empty-Node saving when keep misses an SLO, and, while keep meets them, once after a detected load change, a changed Workload definition or changed settings. Preserve admission, resource bounds, SLO, exact readiness/native acknowledgment, reservations, frozen targets and Ready-subset allocation.

The policy times are `ControlInterval`, `ObservationWindow` and `ComparisonPeriod`. There is no replacement dwell, observation-age TTL or bounded bootstrap timer. The one decision memory is what the configuration was decided for, cleared by a detected load change or a configuration change; no elapsed time is involved.

Effective demand is one load estimate per Workload plus unexpired pending, assigned, queued and deferred requests received before that Workload's load window, divided by its actual window length. Requests received within the window already contribute arrivals and do not add backlog demand again. The estimate rests on the Workload's arrivals over a window that restarts where a change of arrival rate is detected: an exact two-sided binomial test at each control-interval boundary, at significance (1 − SLO percentile/100) divided by the decisions that look at one observation window, ceil(ObservationWindow / ControlInterval), and by the number of boundaries in the window, decides whether the rate changed, and the instant just after an arrival, within one interval of the selected boundary, that best splits the window into two Poisson rates with each part at least the window's mean gap between arrivals long places the change. Capacity, routing and the replay plan for the exact Poisson upper confidence limit of the window's count at level (1 − SLO percentile/100); request energy uses the observed rate. Discarding the configuration already decided on (keep in the committed view) needs a significant shortfall at the shared level above: the one-sided binomial lower tail of the window's measurement (exact, whole counts; the measurement exists once the running serving has been settled for one control interval), or of keep's replayed on-time share carried over to the window's observed arrivals plus the outstanding requests, each judged once (a request of the window still outstanding is in both) (the tail's continuous extension at a fractional count). There is no demand floor. Observed running and returning work is excluded from this backlog term.

After restart, require one control interval of observation, bounded by the configured observation window. Until the complete observation window is available, plans only expand and preserve existing routes.

Validate the existing scheduler settings:

- `transitionReserveFraction`: finite in `[0,1]`, default 0. Positive values require actual Ready/ACK supply for demand multiplied by one plus this fraction through affected transition intervals. Never double-count unready or pledged supply.
- `scaleDownHeadroomFraction`: finite in `[0,1]`, default 0. Final energy-downscale routes and idle cleanup require effective demand multiplied by one plus this fraction, carried on positive integer weights within executor capacity. Do not inflate bridge/reserve demand or actual request energy.
- `comparisonPeriodNanos`: positive integer nanoseconds shared by keep and every candidate. Freeze the selected value in decisions and Run bindings.

Use the same current-demand and SLO rules for reduction and empty-Node saving. No rolling maximum, trend gate or elapsed stabilization period excludes an otherwise eligible candidate; the decision memory above decides only whether candidates are compared, never which one is chosen.

Compare new empty-Node saving with unchanged keep using common-period payback and minimum gain. Gain must be positive and pass both gates. Do not preapply saving to every candidate, cancel its cost as a common term or dispatch targetless saving without admission.

The common comparison period does not grow to accommodate a candidate. Include complete operation energy and nonnegative waiting/serving time. Keep long-transition diagnostics; the energy period is separate from action deadlines and completion evidence.

## Consequences

Current demand, complete physical observations and common-period energy determine selection. Configured reserve and analytical feasibility still require measured SLO validation. Existing scientific raw records remain immutable.

See [현재 수요의 공통 후보 비교](../spec/scheduler/SRS.md#현재-수요의-공통-후보-비교), [현재 유효 수요와 정책 시간](../spec/scheduler/SRS.md#현재-유효-수요와-정책-시간), [전환 예비 용량 비율](../spec/scheduler/SRS.md#전환-예비-용량-비율), [후보와 독립적인 에너지 비교 기간](../spec/scheduler/SRS.md#후보와-독립적인-에너지-비교-기간), and [빈 노드 절전의 에너지 허가](../spec/scheduler/SRS.md#빈-노드-절전의-에너지-허가).

Acceptance covers [현재 수요의 공통 비교 검증](../spec/scheduler/SRS.md#현재-수요의-공통-비교-검증), [전환 예비와 에너지 검증](../spec/scheduler/SRS.md#전환-예비와-에너지-검증), and [고정 비교 기간과 절전 허가 검증](../spec/scheduler/SRS.md#고정-비교-기간과-절전-허가-검증).

