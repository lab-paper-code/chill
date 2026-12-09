# Declared-Batch-Size Artifact Capability

## Status

Accepted

## Context

A measurement session measures one immutable artifact and execution path. The selected firstfloor maximum and any finite artifact capability bound the candidate domain.

## Decision

RKNN artifacts declare `ModelArtifact.input.tensors`: unique runtime names, supported Triton datatypes and positive sample shapes without the batch axis. Other formats obtain model inputs through [Raw-Sample Preprocessing Boundary](0021-raw-sample-preprocessing-boundary.md). Missing or unsupported inputs fail explicitly.

Derived artifacts declare their conversion-fixed batch set in `ModelArtifact.derivation.declaredBatchSizes`. Canonical artifacts have no derivation or finite artifact batch set.

BatchEnergyOptimization requests a ChillServer measurement session. The resolved domain contains powers of two up to firstfloor `MaxBatchSize`, intersected with finite artifact declarations when present. Batch one is required. Preparation resolves and freezes the execution inputs used by that session.

At each batch size, the session prepares a profiling-mode instance, runs saturation and mid levels through the serving Service path, and removes the instance. Batch one also has a sparse level. The load runs in a Job; the session does not create child ProfilingRuns.

Runner initialization warms every initialized batch size. A session instance initializes only its measured batch size. Runtime metadata must agree across the session's instances.

The session observes model-loaded idle power after its final load. Level completion uses the SLO-derived service-record floor and minimum power window.

`SessionResult` preserves the measured batches and optional `SessionStop` with batch, class and reason. Stop classes are `CapacityLimit`, `NotServable` and `NotMeasured`; reaching the largest batch leaves the stop absent. A capacity or service limit preserves preceding measured batches. A boundary at batch one leaves no usable prefix and fails the request. Execution failures retain their original error sentence in request status.

## Consequences

`Complete` reports session completion; consumers still check the stored result's usable batches and identified values.

Session results remain immutable under [Durable Stored-Contract Compatibility](0019-durable-stored-contract-compatibility.md). The [measurement specification](../spec/00_measurement.md) owns level admission, power fitting and profile-use requirements.

