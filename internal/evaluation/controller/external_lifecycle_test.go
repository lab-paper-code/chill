package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	api "github.com/lab-paper-code/chill/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestReleaseUsesOnlyEvaluationWriters(t *testing.T) {
	parent := fixtureRun("external-state")
	startRun(parent)
	condition(&parent.Status.Conditions, 1, api.EvaluationConditionPoolAcquired, metav1.ConditionTrue, "Acquired", "")
	condition(&parent.Status.Conditions, 1, api.EvaluationConditionCleanupComplete, metav1.ConditionFalse, api.EvaluationReasonReturnTimeout, "")
	foreign := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "autonomous-serving", Namespace: parent.Namespace}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	r, _ := fixtureRuntime(t, parent, foreign)
	annotation := `{"reason":"evaluation controls reverted and writers stopped","at":"2026-11-01T12:00:00Z"}`
	if _, err := (&RunReconciler{Runtime: r}).release(context.Background(), parent, annotation); err != nil {
		t.Fatal(err)
	}
	if occupied(parent) || isTrue(parent.Status.Conditions, api.EvaluationConditionPoolAcquired) || len(parent.Status.ReleaseRecords) != 1 {
		t.Fatal("external serving Pod prevented release")
	}
	if isTrue(parent.Status.Conditions, api.EvaluationConditionCleanupComplete) {
		t.Fatal("release erased cleanup failure")
	}
}

func TestInjectionUsesReadyExternalPodUID(t *testing.T) {
	r, _, parent, stage := fixtureStageExecution(t)
	evidence := &injectionEvidence{}
	if err := r.selectInjection(context.Background(), parent, stage, stage.Spec.FailureInjection[0], evidence); err != nil {
		t.Fatal(err)
	}
	if evidence.Record.PodRef == nil || evidence.Record.PodRef.UID != "pod-uid" || len(evidence.Candidates) != 1 || len(evidence.Pods) != 1 || len(evidence.Nodes) != 1 {
		t.Fatalf("external target evidence lost: %+v", evidence)
	}
	pod := &corev1.Pod{}
	if err := r.Client.Get(context.Background(), client.ObjectKey{Namespace: parent.Namespace, Name: "serving"}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	if err := r.Client.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if err := r.selectInjection(context.Background(), parent, stage, stage.Spec.FailureInjection[0], &injectionEvidence{}); err == nil {
		t.Fatal("unready Pod was selected")
	}
}

func TestFaultCandidatesKeepPodSecretsPrivateAndRejectAmbiguousOwners(t *testing.T) {
	r, _, parent, stage := fixtureStageExecution(t)
	evidence := &injectionEvidence{}
	if err := r.selectInjection(context.Background(), parent, stage, stage.Spec.FailureInjection[0], evidence); err != nil {
		t.Fatal(err)
	}
	target := evidence.Candidates[0]
	if !target.PodReady || !target.NodeReady {
		t.Fatal("external readiness evidence lost")
	}
	evidence.Pods[0].Spec.Containers = []corev1.Container{{
		Name: "external", Env: []corev1.EnvVar{{Name: "TOKEN", Value: "never-log-me"}},
	}}
	evidence.Nodes[0].Annotations = map[string]string{"credentials": "never-log-me"}
	raw, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range [][]byte{[]byte("never-log-me"), []byte(`"pods"`), []byte(`"nodes"`)} {
		if bytes.Contains(raw, forbidden) {
			t.Fatalf("unsafe external object evidence: %s", raw)
		}
	}
	evidence.Pods[0].OwnerReferences = append(evidence.Pods[0].OwnerReferences, metav1.OwnerReference{
		APIVersion: api.GroupVersion.String(), Kind: "Workload", UID: "foreign-workload",
	})
	evidence.Candidates = nil
	evidence.selectCandidates(map[string]bool{"workload-uid": true}, "")
	if len(evidence.Candidates) != 0 {
		t.Fatal("ambiguous Workload ownership accepted")
	}
}

func TestParentDeletionGatesStageJobCreation(t *testing.T) {
	for _, step := range []string{api.EvaluationStepFactor, api.EvaluationStepStage, api.EvaluationStepJudge, api.EvaluationStepCleanupJobs} {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			r, _, parent, stage := fixtureStageExecution(t)
			if step == api.EvaluationStepStage {
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: stage.Status.JobRef.Name, Namespace: stage.Namespace}}
				if err := r.Client.Delete(ctx, job); err != nil {
					t.Fatal(err)
				}
			}
			deleted := false
			r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, options ...client.GetOption) error {
					err := c.Get(ctx, key, obj, options...)
					if _, ok := obj.(*batchv1.Job); ok && apierrors.IsNotFound(err) && !deleted {
						deleted = true
						if deleteErr := c.Delete(ctx, parent); deleteErr != nil {
							t.Fatal(deleteErr)
						}
					}
					return err
				},
			})
			job, err := r.job(ctx, stage, parent, stage, step, &api.EvaluationProcedure{Step: step})
			if step == api.EvaluationStepCleanupJobs {
				if err != nil || job == nil {
					t.Fatalf("deletion blocked cleanup: %v", err)
				}
			} else if !errors.Is(err, errParentDeleting) || job != nil {
				t.Fatalf("new effect survived final parent gate: job=%v err=%v", job, err)
			}
		})
	}
}

func TestParentDeletionBetweenInjectionSelectionAndMutation(t *testing.T) {
	for _, boundary := range []string{"selection", "intent", "cordon"} {
		t.Run(boundary, func(t *testing.T) {
			ctx := context.Background()
			r, _, parent, stage := fixtureStageExecution(t)
			base := r.Client.(client.WithWatch)
			cancel := func() {
				t.Helper()
				if err := base.Delete(ctx, parent); err != nil {
					t.Fatal(err)
				}
			}
			if boundary == "selection" {
				r.APIReader = interceptor.NewClient(base, interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
						err := c.List(ctx, list, options...)
						if _, ok := list.(*corev1.NodeList); ok && err == nil {
							cancel()
						}
						return err
					},
				})
			} else {
				r.Client = interceptor.NewClient(base, interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, options ...client.SubResourcePatchOption) error {
						err := c.SubResource(subresource).Patch(ctx, obj, patch, options...)
						if child, ok := obj.(*api.EvaluationStage); ok && err == nil && boundary == "intent" {
							if record := injectionRecord(child, "fault"); record != nil && record.Outcome == injectionRequested {
								cancel()
							}
						}
						return err
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, options ...client.PatchOption) error {
						err := c.Patch(ctx, obj, patch, options...)
						if _, ok := obj.(*corev1.Node); ok && err == nil && boundary == "cordon" {
							cancel()
						}
						return err
					},
				})
			}
			if err := r.injections(ctx, parent, stage); !errors.Is(err, errInjectionUpdated) {
				t.Fatal(err)
			}
			node := &corev1.Node{}
			if err := base.Get(ctx, client.ObjectKey{Name: "node"}, node); err != nil {
				t.Fatal(err)
			}
			if node.Spec.Unschedulable != (boundary == "cordon") {
				t.Fatalf("unexpected cordon after cancellation: %v", node.Spec.Unschedulable)
			}
			if err := base.Get(ctx, client.ObjectKey{Namespace: parent.Namespace, Name: "serving"}, &corev1.Pod{}); err != nil {
				t.Fatalf("serving Pod deleted after cancellation: %v", err)
			}
			record := injectionRecord(stage, "fault")
			if boundary == "cordon" {
				if record.Outcome != injectionUnknown || !meta.IsStatusConditionFalse(stage.Status.Conditions, api.EvaluationConditionExecutionComplete) {
					t.Fatalf("partial mutation lost uncertainty: %+v", stage.Status)
				}
			} else if record.Outcome != injectionInvalid || stage.Status.MeasurementVerdict != api.MeasurementINVALID || meta.IsStatusConditionFalse(stage.Status.Conditions, api.EvaluationConditionExecutionComplete) {
				t.Fatalf("cancelled effect changed execution axis: %+v", stage.Status)
			}
		})
	}
}

func TestDeletingParentObservesRunningStageAndFinishesCleanup(t *testing.T) {
	ctx := context.Background()
	r, store, parent, stage := fixtureStageExecution(t)
	if err := r.Client.Delete(ctx, parent); err != nil {
		t.Fatal(err)
	}
	reconciler := StageReconciler{Runtime: r}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stage)}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Get(ctx, request.NamespacedName, stage); err != nil {
		t.Fatal(err)
	}
	if stage.Status.FinishedAt != nil || findProcedure(stage.Status.Procedures, api.EvaluationStepStage).FinishedAt != nil || len(stage.Status.InjectionRecords) != 0 {
		t.Fatalf("running Job was not observed without new injection: %+v", stage.Status)
	}
	for _, step := range []string{api.EvaluationStepStage, api.EvaluationStepCleanupJobs} {
		result := map[string]any{"schemaVersion": "evaluation-step.v1alpha1", "runUID": parent.UID, "stageUID": stage.UID, "stageID": stage.Spec.StageID, "step": step, "execution": map[string]string{"status": complete}, "startedAt": fixtureTime, "finishedAt": fixtureTime}
		if step == api.EvaluationStepCleanupJobs {
			result["cleanup"] = map[string]string{"status": complete, "reason": complete}
		}
		store.put(evidenceKey(parent.UID, scope(stage.Spec.StageID)+"/"+step+"/result.json"), result)
	}
	for range 4 {
		if _, err := reconciler.Reconcile(ctx, request); err != nil {
			t.Fatal(err)
		}
		if err := r.Client.Get(ctx, request.NamespacedName, stage); err != nil {
			t.Fatal(err)
		}
		if stage.Status.FinishedAt != nil {
			break
		}
	}
	judge := findProcedure(stage.Status.Procedures, api.EvaluationStepJudge)
	if stage.Status.FinishedAt == nil || judge != nil && judge.JobRef != nil || !isTrue(stage.Status.Conditions, api.EvaluationConditionStageCleanupComplete) {
		t.Fatalf("parent deletion stalled or launched judgment: %+v", stage.Status)
	}
	execution := meta.FindStatusCondition(stage.Status.Conditions, api.EvaluationConditionExecutionComplete)
	if execution == nil || execution.Status != metav1.ConditionFalse || execution.Reason != "Deleted" {
		t.Fatalf("parent deletion lost terminal boundary: %+v", execution)
	}
}

func TestDeletingParentAdoptsUnrecordedProcedureJob(t *testing.T) {
	for _, step := range []string{api.EvaluationStepFactor, api.EvaluationStepStage} {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			r, _, parent, stage := fixtureStageExecution(t)
			job, err := r.job(ctx, stage, parent, stage, step, &api.EvaluationProcedure{Step: step})
			if err != nil {
				t.Fatal(err)
			}
			job.UID = "unrecorded-job-uid"
			if err := r.Client.Update(ctx, job); err != nil {
				t.Fatal(err)
			}
			before := stage.DeepCopy()
			stage.Status.JobRef, stage.Status.PodRef = nil, nil
			stage.Status.Procedures = []api.EvaluationProcedure{{Step: step}}
			if step == api.EvaluationStepStage {
				stage.Status.Procedures = append([]api.EvaluationProcedure{{Step: api.EvaluationStepFactor, FinishedAt: stage.Status.StartedAt}}, stage.Status.Procedures...)
			}
			if err := r.patchStatus(ctx, stage, before); err != nil {
				t.Fatal(err)
			}
			if err := r.Client.Delete(ctx, parent); err != nil {
				t.Fatal(err)
			}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(stage)}
			if _, err := (&StageReconciler{Runtime: r}).Reconcile(ctx, request); err != nil {
				t.Fatal(err)
			}
			if err := r.Client.Get(ctx, request.NamespacedName, stage); err != nil {
				t.Fatal(err)
			}
			p := findProcedure(stage.Status.Procedures, step)
			if p == nil || p.JobRef == nil || p.JobRef.UID != job.UID || p.FinishedAt != nil || stage.Status.FinishedAt != nil {
				t.Fatalf("deletion lost an unrecorded running Job: %+v", stage.Status)
			}
			cleanup := &batchv1.Job{}
			err = r.Client.Get(ctx, client.ObjectKey{Namespace: stage.Namespace, Name: uidName(stage.UID) + "-cleanup"}, cleanup)
			if !apierrors.IsNotFound(err) {
				t.Fatalf("cleanup ran before unrecorded Job was observed: %v", err)
			}
		})
	}
}

func TestInjectionPostIntentReadFailureKeepsEffectBoundary(t *testing.T) {
	for _, boundary := range []string{"first-cordon", "first-delete", "first-cordon-conflict", "after-cordon"} {
		t.Run(boundary, func(t *testing.T) {
			ctx := context.Background()
			r, store, parent, stage := fixtureStageExecution(t)
			r.Now = func() time.Time { return fixtureTime.Add(123456789 * time.Nanosecond) }
			if boundary == "first-delete" {
				stage.Spec.FailureInjection[0].Action = "delete-serving-pod"
				if err := r.Client.Update(ctx, stage); err != nil {
					t.Fatal(err)
				}
			}
			base := r.Client.(client.WithWatch)
			transient := errors.New("temporary final parent read failure")
			armed, faulted, conflicted := false, false, false
			fractionalIntentSeen, roundedIntentSeen := false, false
			var localRequestedAt *metav1.Time
			r.Client = interceptor.NewClient(base, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, options ...client.SubResourcePatchOption) error {
					if child, ok := obj.(*api.EvaluationStage); ok && boundary == "first-cordon-conflict" && faulted && !conflicted && injectionRecord(child, "fault") == nil {
						conflicted = true
						live := &api.EvaluationStage{}
						if err := base.Get(ctx, client.ObjectKeyFromObject(child), live); err != nil {
							t.Fatal(err)
						}
						before := live.DeepCopy()
						live.Status.CurrentProcedure = "retained-concurrent-status"
						if err := base.Status().Patch(ctx, live, client.MergeFrom(before)); err != nil {
							t.Fatal(err)
						}
						return apierrors.NewConflict(schema.GroupResource{Group: "edge.dacs.io", Resource: "evaluationstages"}, child.Name, transient)
					}
					request := obj
					if child, ok := obj.(*api.EvaluationStage); ok {
						if record := injectionRecord(child, "fault"); record != nil && record.Outcome == injectionRequested {
							localRequestedAt = record.RequestedAt
							fractionalIntentSeen = record.RequestedAt.Time.Nanosecond() != 0
						}
						data, err := json.Marshal(child)
						if err != nil {
							t.Fatal(err)
						}
						roundtrip := &api.EvaluationStage{}
						if err := json.Unmarshal(data, roundtrip); err != nil {
							t.Fatal(err)
						}
						request = roundtrip
					}
					err := c.SubResource(subresource).Patch(ctx, request, patch, options...)
					if child, ok := obj.(*api.EvaluationStage); ok && err == nil {
						data, marshalErr := json.Marshal(request)
						if marshalErr != nil {
							t.Fatal(marshalErr)
						}
						response := &api.EvaluationStage{}
						if err := json.Unmarshal(data, response); err != nil {
							t.Fatal(err)
						}
						*child = *response
						if record := injectionRecord(child, "fault"); record != nil && record.Outcome == injectionRequested {
							roundedIntentSeen = record.RequestedAt.Time.Nanosecond() == 0
						}
					}
					if child, ok := obj.(*api.EvaluationStage); ok && err == nil && boundary != "after-cordon" {
						if record := injectionRecord(child, "fault"); record != nil && record.Outcome == injectionRequested {
							armed = true
						}
					}
					return err
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, options ...client.PatchOption) error {
					err := c.Patch(ctx, obj, patch, options...)
					if _, ok := obj.(*corev1.Node); ok && err == nil && boundary == "after-cordon" {
						armed = true
					}
					return err
				},
			})
			r.APIReader = interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, options ...client.GetOption) error {
					if _, ok := obj.(*api.EvaluationRun); ok && armed && !faulted {
						if localRequestedAt == nil || localRequestedAt.Time.Nanosecond() == 0 {
							t.Fatal("Patch roundtrip erased the local fractional intent")
						}
						faulted = true
						return transient
					}
					return c.Get(ctx, key, obj, options...)
				},
			})
			err := r.injections(ctx, parent, stage)
			if !fractionalIntentSeen || !roundedIntentSeen {
				t.Fatal("regression must cross the fractional intent / persisted-second Patch boundary")
			}
			if boundary == "after-cordon" {
				if !errors.Is(err, errInjectionUpdated) {
					t.Fatal(err)
				}
			} else if !errors.Is(err, transient) {
				t.Fatalf("pre-mutation failure did not requeue: %v", err)
			}
			saved := &api.EvaluationStage{}
			if err := base.Get(ctx, client.ObjectKeyFromObject(stage), saved); err != nil {
				t.Fatal(err)
			}
			node := &corev1.Node{}
			if err := base.Get(ctx, client.ObjectKey{Name: "node"}, node); err != nil {
				t.Fatal(err)
			}
			if node.Spec.Unschedulable != (boundary == "after-cordon") {
				t.Fatalf("unexpected node mutation: %+v", node.Spec)
			}
			if err := base.Get(ctx, client.ObjectKey{Namespace: parent.Namespace, Name: "serving"}, &corev1.Pod{}); err != nil {
				t.Fatalf("read failure deleted serving Pod: %v", err)
			}
			key := evidenceKey(parent.UID, scope(stage.Spec.StageID)+"/injections/fault.json")
			if boundary == "after-cordon" {
				record := injectionRecord(saved, "fault")
				if record == nil || record.Outcome != injectionUnknown || record.RequestedAt == nil || record.NodeRef == nil || !meta.IsStatusConditionFalse(saved.Status.Conditions, api.EvaluationConditionExecutionComplete) || len(store[key]) == 0 {
					t.Fatalf("issued cordon lost remote-effect evidence: %+v", saved.Status)
				}
				return
			}
			if len(saved.Status.InjectionRecords) != 0 || len(store[key]) != 0 || meta.IsStatusConditionFalse(saved.Status.Conditions, api.EvaluationConditionExecutionComplete) {
				t.Fatalf("unissued mutation became remote-effect evidence: %+v", saved.Status)
			}
			if boundary == "first-cordon-conflict" && (!conflicted || saved.Status.CurrentProcedure != "retained-concurrent-status") {
				t.Fatalf("intent reset lost a concurrent status update: %+v", saved.Status)
			}
			if err := r.injections(ctx, parent, saved); !errors.Is(err, errInjectionUpdated) {
				t.Fatal(err)
			}
			record := injectionRecord(saved, "fault")
			if record == nil || record.Outcome != complete || meta.IsStatusConditionFalse(saved.Status.Conditions, api.EvaluationConditionExecutionComplete) {
				t.Fatalf("transient read prevented a safe retry: %+v", saved.Status)
			}
		})
	}
}
