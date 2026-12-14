package observation

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	serving "github.com/lab-paper-code/chill/internal/serving"

	"github.com/lab-paper-code/chill/internal/evidencestore"
)

// A real file-backed immutable boundary keeps archive tests about retained
// objects and failures, not about a mock returning the input it received.
type observationArchive struct {
	directory string
	fail      bool
	failKey   string
	statErr   error
	mu        sync.Mutex
	outcomes  map[string]evidencestore.CreateOutcome
	// puts counts every call per key, failed ones included.
	puts  map[string]int
	order []string
}

func (a *observationArchive) Stat(ctx context.Context, location evidencestore.ObjectLocation) (evidencestore.ObjectIdentity, error) {
	if err := ctx.Err(); err != nil {
		return evidencestore.ObjectIdentity{}, err
	}
	if a.statErr != nil {
		return evidencestore.ObjectIdentity{}, a.statErr
	}
	info, err := os.Stat(filepath.Join(a.directory, location.Key))
	if errors.Is(err, os.ErrNotExist) {
		err = evidencestore.ErrNotFound
	}
	if err != nil {
		return evidencestore.ObjectIdentity{}, err
	}
	return evidencestore.ObjectIdentity{Store: location.Store, Key: location.Key, Size: info.Size()}, nil
}

func (a *observationArchive) StreamImmutable(_ context.Context, location evidencestore.ObjectLocation, produce func(io.Writer) error) (evidencestore.Receipt, error) {
	var buffer bytes.Buffer
	if err := produce(&buffer); err != nil {
		return evidencestore.Receipt{}, err
	}
	identity := evidencestore.ObjectIdentity{Store: location.Store, Key: location.Key, Size: int64(buffer.Len())}
	a.mu.Lock()
	if a.puts == nil {
		a.puts = map[string]int{}
	}
	a.puts[identity.Key]++
	a.order = append(a.order, identity.Key)
	a.mu.Unlock()
	if a.fail || a.failKey != "" && strings.Contains(identity.Key, a.failKey) {
		return evidencestore.Receipt{}, errors.New("archive unavailable")
	}
	if err := identity.Validate(); err != nil {
		return evidencestore.Receipt{}, err
	}
	data, err := io.ReadAll(&buffer)
	if err != nil || int64(len(data)) != identity.Size {
		return evidencestore.Receipt{}, errors.Join(err, errors.New("incomplete archive write"))
	}
	name := filepath.Join(a.directory, identity.Key)
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return evidencestore.Receipt{}, err
	}
	outcome := evidencestore.CreateOutcomeCreated
	if existing, err := os.ReadFile(name); err == nil {
		if !bytes.Equal(existing, data) {
			return evidencestore.Receipt{}, errors.New("immutable object conflict")
		}
		outcome = evidencestore.CreateOutcomeExisting
	} else if err := os.WriteFile(name, data, 0600); err != nil {
		return evidencestore.Receipt{}, err
	}
	a.mu.Lock()
	if a.outcomes == nil {
		a.outcomes = map[string]evidencestore.CreateOutcome{}
	}
	a.outcomes[identity.Key] = outcome
	a.mu.Unlock()
	return evidencestore.Receipt{SchemaVersion: evidencestore.ReceiptSchemaVersion, Object: identity, Outcome: outcome}, nil
}

type pausedObservationArchive struct {
	*observationArchive
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (a *pausedObservationArchive) StreamImmutable(ctx context.Context, location evidencestore.ObjectLocation, produce func(io.Writer) error) (evidencestore.Receipt, error) {
	pause := false
	a.once.Do(func() {
		pause = true
		close(a.entered)
	})
	if pause {
		<-a.resume
	}
	return a.observationArchive.StreamImmutable(ctx, location, produce)
}

// observationClock chooses the write time, and so the segment file, in tests.
type observationClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *observationClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *observationClock) set(at time.Time) {
	c.mu.Lock()
	c.at = at
	c.mu.Unlock()
}

var observationTestHour = time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)

// clockedObservationLog writes at clock time; its process started at started.
func clockedObservationLog(t testing.TB, config ObservationLogConfig, started time.Time) (*ObservationLog, *observationClock) {
	t.Helper()
	if config.Retention == 0 {
		config.Retention = 2 * time.Hour
	}
	if config.Directory == "" {
		config.Directory = t.TempDir()
	}
	if config.Store == "" {
		config.Store = "evidence"
	}
	if config.Writer == nil {
		config.Writer = &observationArchive{directory: t.TempDir()}
	}
	clock := &observationClock{at: started}
	config.Now = clock.now
	// This fixture explicitly starts after a quiescent clean predecessor;
	// an empty directory by itself is not production recovery evidence.
	marker := filepath.Join(config.Directory, "async-run.json")
	if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
		data, err := json.Marshal(observationRunState{Started: started, Clean: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	observationLog, err := NewObservationLog(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = observationLog.Close(context.Background()) })
	return observationLog, clock
}

func awaitObservationLogOperation(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("observation log operation blocked behind remote publication")
	}
}

func TestObservationLogUploadAllowsRuntimeIngressAndConcurrentClose(t *testing.T) {
	ctx := context.Background()
	archive := &pausedObservationArchive{
		observationArchive: &observationArchive{directory: t.TempDir()},
		entered:            make(chan struct{}), resume: make(chan struct{}),
	}
	observationLog, clock := clockedObservationLog(t, ObservationLogConfig{Writer: archive}, observationTestHour.Add(59*time.Minute))
	var release sync.Once
	resume := func() { release.Do(func() { close(archive.resume) }) }
	t.Cleanup(resume)
	runtime, err := newObservedRuntime(t, ctx, serving.RuntimeConfig{ObservationLog: observationLog})
	if err != nil {
		t.Fatal(err)
	}
	definition := &serving.Definition{Admission: serving.Admission{Policy: serving.AdmissionPolicyReject, MaxQueuedRequests: 1024}, Name: "workload", UID: "uid", Generation: 1, Model: serving.Model{UID: "model", Generation: 1}, SLO: serving.SLO{Percentile: 99, TargetLatency: time.Second}}
	if err := runtime.Publish(definition); err != nil {
		t.Fatal(err)
	}
	appendRequest := func() {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			receipt, err := runtime.Receive(definition.Name, time.Now())
			if err == nil {
				err = runtime.Response(receipt, "rejected", "InvalidInput")
			}
			done <- err
		}()
		awaitObservationLogOperation(t, done)
	}
	appendRequest()
	clock.set(observationTestHour.Add(time.Hour + 30*time.Second))
	flushDone := make(chan error, 1)
	go func() { flushDone <- observationLog.Flush(ctx) }()
	select {
	case <-archive.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("flush never reached the file-backed archive")
	}
	appendRequest()
	appendRequest()
	var observations ObservationResult
	readDone := make(chan error, 1)
	go func() {
		var err error
		observations, err = observationLog.Query(context.Background(), definition.UID, time.Time{}, time.Time{}, nil, nil, 0, "", "")
		readDone <- err
	}()
	awaitObservationLogOperation(t, readDone)
	if observations.Total != 3 || observations.Outcomes["rejected"] != 3 || len(observations.Requests) != 3 {
		t.Fatalf("request rows unavailable during upload: %+v", observations)
	}
	operations := []func(context.Context) error{observationLog.Flush, observationLog.Close, observationLog.Flush, observationLog.Close}
	done := make(chan error, len(operations))
	for _, operation := range operations {
		go func(operation func(context.Context) error) { done <- operation(ctx) }(operation)
	}
	resume()
	awaitObservationLogOperation(t, flushDone)
	for range operations {
		awaitObservationLogOperation(t, done)
	}
	rows := gunzipLines(t, filepath.Join(archive.directory, observationArchivePrefix+"20261020T10", "requests.jsonl.gz"))
	if len(rows) != 1 || !strings.Contains(rows[0], `"kind":"final"`) {
		t.Fatalf("past hour archive lost or invented rows: %q", rows)
	}
	if !observationLog.Health().Healthy {
		t.Fatalf("concurrent archive passes changed local health: %+v", observationLog.Health())
	}
}

func gunzipLines(t *testing.T, name string) []string {
	t.Helper()
	file, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func TestObservationSegmentsFollowWriteMinute(t *testing.T) {
	observationLog, clock := clockedObservationLog(t, ObservationLogConfig{}, observationTestHour)
	for _, at := range []time.Time{observationTestHour.Add(3*time.Minute + 59*time.Second), observationTestHour.Add(4 * time.Minute), observationTestHour.Add(time.Hour)} {
		clock.set(at)
		// The event time does not choose the file; the write time does.
		if err := observationLog.ManagementEvent(serving.ManagementEvent{WorkloadUID: "uid", Kind: "apply", At: observationTestHour}); err != nil {
			t.Fatal(err)
		}
	}
	if err := observationLog.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"20261020T10/management.03.jsonl", "20261020T10/management.04.jsonl", "20261020T11/management.00.jsonl"} {
		data, err := os.ReadFile(filepath.Join(observationLog.root, name))
		if err != nil || bytes.Count(data, []byte{'\n'}) != 1 {
			t.Fatalf("%s: %q %v", name, data, err)
		}
	}
}

func seedObservationMinutes(t *testing.T, observationLog *ObservationLog, clock *observationClock, minutes ...time.Time) {
	t.Helper()
	for index, at := range minutes {
		clock.set(at)
		id := "request-" + at.Format("1504")
		d := &serving.Definition{Name: "workload", UID: "uid", Generation: int64(index + 1)}
		if err := observationLog.DefinitionRecord(d); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"received", "accepted", "response_finished"} {
			if err := observationLog.RequestEvent(serving.RequestEvent{RequestID: id, WorkloadUID: "uid", Definition: d.Identity(), Kind: kind, At: at, ReceivedAt: at, Outcome: map[string]string{"response_finished": outcomeCompleted}[kind]}); err != nil {
				t.Fatal(err)
			}
		}
		if err := observationLog.RequestClosed(id, serving.RequestTimings{}); err != nil {
			t.Fatal(err)
		}
		snapshot := serving.SchedulerSnapshot{At: at, Workloads: []*serving.Definition{d}}
		if err := observationLog.SchedulerRecord(SchedulerObservation{At: at, Snapshot: &snapshot}); err != nil {
			t.Fatal(err)
		}
		if err := observationLog.ManagementEvent(serving.ManagementEvent{WorkloadUID: "uid", Kind: "apply", At: at}); err != nil {
			t.Fatal(err)
		}
	}
	// Seeded historical fixtures are complete before corruption/retention setup.
	if err := observationLog.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A past hour no longer changes, so a completed hour is never sent again.
// Partial uploads are retried, including after restart. Re-sending stored hours
// every minute drew S3 connection resets (D-R6-7).
func TestObservationArchiveRetriesFailedHour(t *testing.T) {
	ctx := context.Background()
	archive := &observationArchive{directory: t.TempDir(), failKey: "scheduler"}
	observationLog, clock := clockedObservationLog(t, ObservationLogConfig{Writer: archive}, observationTestHour)
	seedObservationMinutes(t, observationLog, clock, observationTestHour.Add(10*time.Second), observationTestHour.Add(time.Minute+10*time.Second))
	hour := filepath.Join(observationLog.root, "20261020T10")
	clock.set(observationTestHour.Add(time.Hour + 5*time.Minute))
	if err := observationLog.ManagementEvent(serving.ManagementEvent{WorkloadUID: "uid", Kind: "apply", At: clock.now()}); err != nil {
		t.Fatal(err)
	}
	if err := observationLog.Flush(ctx); err == nil {
		t.Fatal("failed stream upload was hidden")
	}
	markerKey := observationArchivePrefix + "20261020T10/" + observationArchiveComplete
	if archive.puts[markerKey] != 0 || observationLog.archived[observationTestHour] {
		t.Fatal("partial stream upload marked the hour complete")
	}
	if _, err := os.Stat(filepath.Join(archive.directory, markerKey)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial stream upload published a marker: %v", err)
	}
	if _, err := os.Stat(hour); err != nil {
		t.Fatalf("failed archive lost its local hour: %v", err)
	}
	archive.failKey = ""
	if err := observationLog.Close(ctx); err != nil {
		t.Fatal(err)
	}
	observationLog, clock = clockedObservationLog(t, observationLog.config, clock.now())
	clock.set(observationTestHour.Add(time.Hour + 6*time.Minute))
	if err := observationLog.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if archive.order[len(archive.order)-1] != markerKey {
		t.Fatalf("completion marker was not uploaded last: %v", archive.order)
	}
	if info, err := os.Stat(filepath.Join(archive.directory, markerKey)); err != nil || info.Size() <= 0 {
		t.Fatalf("completion marker must be nonempty: %v %v", info, err)
	}
	// Hours written before resources/cluster were introduced remain archivable.
	writtenStreams := []string{observationRequestStream, observationSchedulerStream, observationManagementStream, observationCatalogStream}
	for _, stream := range writtenStreams {
		var want []string
		for _, minute := range []string{"00", "01"} {
			data, err := os.ReadFile(filepath.Join(hour, stream+"."+minute+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")...)
		}
		got := gunzipLines(t, filepath.Join(archive.directory, observationArchivePrefix+"20261020T10", stream+".jsonl.gz"))
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s archive differs from its minute files:\n got %q\nwant %q", stream, got, want)
		}
	}
	if _, err := os.Stat(hour); err != nil {
		t.Fatalf("the previous hour was deleted: %v", err)
	}
	clock.set(observationTestHour.Add(2*time.Hour + time.Minute))
	if err := observationLog.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(hour); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("uploaded hour was kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(observationLog.root, "20261020T11")); err != nil {
		t.Fatalf("the previous hour was deleted: %v", err)
	}
	if archive.puts[markerKey] != 1 {
		t.Fatalf("completed hour marker sent %d times, want 1", archive.puts[markerKey])
	}
	for _, stream := range writtenStreams {
		key := observationArchivePrefix + "20261020T10/" + stream + ".jsonl.gz"
		if archive.puts[key] != 2 {
			t.Fatalf("%s sent %d times, want 2", stream, archive.puts[key])
		}
	}
	for _, stream := range []string{observationResourcesStream, observationClusterStream} {
		key := observationArchivePrefix + "20261020T10/" + stream + ".jsonl.gz"
		if archive.puts[key] != 0 {
			t.Fatalf("absent %s stream was uploaded", stream)
		}
		if _, err := os.Stat(filepath.Join(archive.directory, key)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("absent %s stream archive exists: %v", stream, err)
		}
	}
}

func TestObservationStartTruncatesTornLines(t *testing.T) {
	config := ObservationLogConfig{Directory: t.TempDir()}
	observationLog, clock := clockedObservationLog(t, config, observationTestHour)
	config = observationLog.config
	seedObservationMinutes(t, observationLog, clock, observationTestHour.Add(time.Second))
	if err := observationLog.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	torn := []string{
		filepath.Join(observationLog.root, "20261020T10", "management.00.jsonl"),
		filepath.Join(observationLog.root, observationDefinitionsFile),
	}
	for _, name := range torn {
		file, err := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString(`{"workloadUID":"uid","kind":`); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	restored, _ := clockedObservationLog(t, config, observationTestHour)
	for _, name := range torn {
		data, err := os.ReadFile(name)
		if err != nil || bytes.Count(data, []byte{'\n'}) != 1 || data[len(data)-1] != '\n' {
			t.Fatalf("%s kept a torn line: %q %v", name, data, err)
		}
	}
	if err := restored.ManagementEvent(serving.ManagementEvent{WorkloadUID: "uid", Kind: "apply", At: observationTestHour}); err != nil {
		t.Fatal(err)
	}
	result, err := restored.Query(context.Background(), "uid", time.Time{}, time.Time{}, nil, nil, 0, "", "")
	if err != nil || len(result.Management) != 2 || result.Total != 1 || len(result.Definitions) != 1 {
		t.Fatalf("repaired files lost records: %+v %v", result, err)
	}
}

func TestObservationQueriesOpenOnlyTheirRange(t *testing.T) {
	observationLog, clock := clockedObservationLog(t, ObservationLogConfig{}, observationTestHour)
	from := observationTestHour.Add(30 * time.Minute)
	seedObservationMinutes(t, observationLog, clock, observationTestHour.Add(time.Second), from.Add(-30*time.Second), from.Add(time.Second))
	// Files outside each query's range would fail any read.
	for _, name := range []string{"requests.00", "management.00", "management.31", "scheduler.00", "scheduler.33"} {
		if err := os.WriteFile(filepath.Join(observationLog.root, "20261020T10", name+".jsonl"), []byte("not json\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	to := from.Add(2 * time.Second)
	if result, err := observationLog.Query(context.Background(), "uid", from, to, nil, nil, 0, "", ""); err != nil || result.Total != 1 || len(result.Management) != 1 {
		t.Fatalf("workload query: %+v %v", result, err)
	}
	if load, err := observationLog.LoadWindow(context.Background(), from, to); err != nil || len(load.Arrivals) != 1 {
		t.Fatalf("load window: %+v %v", load, err)
	}
	if page, _, _, _, err := observationLog.SchedulerObservationPage(context.Background(), from, to, 10, 0, SchedulerObservationSelection{}); err != nil || len(page) != 1 {
		t.Fatalf("scheduler page: %+v %v", page, err)
	}
	if power, err := observationLog.OperatingPower(context.Background(), from, to, nil, 10); err != nil || power.GapUntil != nil {
		t.Fatalf("operating power: %+v %v", power, err)
	}
	if !observationLog.Health().Healthy {
		t.Fatalf("a query opened a file outside its range: %+v", observationLog.Health())
	}
}

func TestObservationGapBeforeLocalRetention(t *testing.T) {
	observationLog, clock := clockedObservationLog(t, ObservationLogConfig{}, observationTestHour.Add(5*time.Minute))
	seedObservationMinutes(t, observationLog, clock, observationTestHour.Add(10*time.Minute))
	early, start := observationTestHour, observationTestHour.Add(5*time.Minute)
	result, err := observationLog.Query(context.Background(), "uid", early, early.Add(time.Hour), nil, nil, 0, "", "")
	if err != nil || result.GapUntil == nil || !result.GapUntil.Equal(start) || result.Total != 1 {
		t.Fatalf("workload gap: %+v %v", result, err)
	}
	load, err := observationLog.LoadWindow(context.Background(), early, early.Add(time.Hour))
	if err != nil || load.GapUntil == nil || !load.GapUntil.Equal(start) {
		t.Fatalf("load gap: %+v %v", load, err)
	}
	power, err := observationLog.OperatingPower(context.Background(), early, early.Add(time.Hour), nil, 10)
	if err != nil || power.GapUntil == nil || power.Complete || !strings.Contains(strings.Join(power.Reasons, " "), "stream unavailable") {
		t.Fatalf("power gap: %+v %v", power, err)
	}
	if fresh, err := observationLog.Query(context.Background(), "uid", start, start.Add(time.Hour), nil, nil, 0, "", ""); err != nil || fresh.GapUntil != nil {
		t.Fatalf("retained interval reported a gap: %+v %v", fresh, err)
	}
}

func TestObservationQueryDuringDeletionKeepsResult(t *testing.T) {
	ctx := context.Background()
	observationLog, clock := clockedObservationLog(t, ObservationLogConfig{}, observationTestHour)
	seedObservationMinutes(t, observationLog, clock, observationTestHour.Add(time.Second), observationTestHour.Add(time.Minute))
	want, err := observationLog.Query(context.Background(), "uid", time.Time{}, time.Time{}, nil, nil, 0, "", "")
	if err != nil || want.Total != 2 {
		t.Fatalf("seeded rows: %+v %v", want, err)
	}
	read, err := observationLog.prepare(ctx, map[string][2]time.Time{observationRequestStream: {}})
	if err != nil {
		t.Fatal(err)
	}
	defer read.close()
	clock.set(observationTestHour.Add(3 * time.Hour))
	if err := observationLog.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(observationLog.root, "20261020T10")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hour was not deleted: %v", err)
	}
	rows, err := observationLog.requestRows(read, func(*requestEnvelope) bool { return true })
	if err != nil || len(rows) != len(want.Requests) {
		t.Fatalf("deletion changed an open read: %+v %v", rows, err)
	}
	// Concurrent reads and deletion under -race.
	seedObservationMinutes(t, observationLog, clock, observationTestHour.Add(3*time.Hour))
	clock.set(observationTestHour.Add(6 * time.Hour))
	done := make(chan error, 1)
	go func() { done <- observationLog.Flush(ctx) }()
	for range 20 {
		if _, err := observationLog.Query(context.Background(), "uid", time.Time{}, time.Time{}, nil, nil, 0, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	awaitObservationLogOperation(t, done)
}

//nolint:gocyclo // Every final row field against its event.
func TestRequestFinalRowMatchesEventCohort(t *testing.T) {
	observationLog, _ := clockedObservationLog(t, ObservationLogConfig{}, observationTestHour)
	d := &serving.Definition{Name: "workload", UID: "uid", Generation: 1, SLO: serving.SLO{Percentile: 95, TargetLatency: time.Second}}
	if err := observationLog.DefinitionRecord(d); err != nil {
		t.Fatal(err)
	}
	received := observationTestHour.Add(time.Second)
	at := func(ms int) time.Time { return received.Add(time.Duration(ms) * time.Millisecond) }
	assignment := &serving.Assignment{Node: serving.NodeReference{Name: "node", UID: "node-uid"}, Instance: "i1", Profile: "p1", DispatchedAt: at(20)}
	native := &serving.BackendProgress{Phase: "finished", BatchID: 7, BatchSize: 2, QueueMS: 3, ServiceMS: 40, BackendMS: 45, NativeElapsedMS: 50, DecisionID: "decision", ExecutionComplete: true}
	for _, e := range []serving.RequestEvent{
		{Kind: "received", At: received},
		{Kind: "validated", At: at(5), ElapsedNanos: int64(5 * time.Millisecond)},
		{Kind: "accepted", At: at(10), ElapsedNanos: int64(10 * time.Millisecond)},
		{Kind: serving.RequestRowAssigned, At: at(20), ElapsedNanos: int64(20 * time.Millisecond), Assignment: assignment},
		{Kind: "backend_queued", At: at(30)},
		{Kind: "backend_running", At: at(40)},
		{Kind: "backend_finished", At: at(90), NativeProgress: native, ExecutionComplete: true},
		{Kind: "backend_exchange_finished", At: at(95), ElapsedNanos: int64(95 * time.Millisecond), Outcome: outcomeCompleted, ClientSpanNanos: 7},
		{Kind: "response_finished", At: at(100), ElapsedNanos: int64(100 * time.Millisecond), Outcome: outcomeCompleted},
	} {
		e.RequestID, e.WorkloadUID, e.Definition, e.ReceivedAt = restoredRequest, d.UID, d.Identity(), received
		if err := observationLog.RequestEvent(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := observationLog.RequestClosed(restoredRequest, serving.RequestTimings{}); err != nil {
		t.Fatal(err)
	}
	result, err := observationLog.Query(context.Background(), d.UID, received, received.Add(time.Second), nil, nil, 0, "", "")
	if err != nil || len(result.Requests) != 1 || len(result.Cohorts) != 1 {
		t.Fatalf("final row: %+v %v", result, err)
	}
	row := result.Requests[0]
	ms := func(value *int64) int64 { return *value / int64(time.Millisecond) }
	if row.Kind != serving.RequestRowFinal || row.DefinitionID != d.Identity() || row.ProfileID != "p1" || row.Instance != "i1" || row.DecisionID != "decision" ||
		ms(row.ValidatedNanos) != 5 || ms(row.AcceptedNanos) != 10 || ms(row.DispatchedNanos) != 20 || ms(row.QueuedNanos) != 30 ||
		ms(row.RunningNanos) != 40 || ms(row.ExecutedNanos) != 90 || ms(row.ExchangeNanos) != 95 || ms(row.ElapsedNanos) != 100 ||
		row.BatchID != 7 || row.BatchSize != 2 || *row.NativeElapsedMS != 50 || !row.ExecutionComplete || row.ClientSpanNanos != 7 || row.DispatchedAt != nil {
		t.Fatalf("final row fields: %+v", row)
	}
	cohort := result.Cohorts[0]
	if len(cohort.LatencyNanos) != 1 || cohort.LatencyNanos[0] != float64(100*time.Millisecond) ||
		len(cohort.CompletionResidualNanos) != 1 || cohort.CompletionResidualNanos[0] != float64(30*time.Millisecond) {
		t.Fatalf("latency or completion residual: %+v", cohort)
	}
}

// A fast call settled by the exchange before its CHILL_PROGRESS lines arrive
// keeps the running offset those lines would have folded, and queues at the
// firstfloor receipt (the queued line comes after body decode, `ingress` later).
// Lines folded before the call settles keep their values.
func TestExchangeFinishedRecordDatesStagesLikeProgressLines(t *testing.T) {
	observationLog, _ := clockedObservationLog(t, ObservationLogConfig{}, observationTestHour)
	d := &serving.Definition{Name: "workload", UID: "uid", Generation: 1, SLO: serving.SLO{Percentile: 95, TargetLatency: time.Second}}
	if err := observationLog.DefinitionRecord(d); err != nil {
		t.Fatal(err)
	}
	received := observationTestHour.Add(time.Second)
	nativeReceived := received.Add(2*time.Millisecond + 345*time.Nanosecond) // worker clock
	ingress := 37_011 * time.Nanosecond
	started := nativeReceived.Add(1_190_123 * time.Nanosecond)
	finished := started.Add(2_370_456 * time.Nanosecond)
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	record := serving.BackendProgress{Phase: "finished", At: finished, BatchID: 1, BatchSize: 1,
		QueueMS: ms(started.Sub(nativeReceived)), NativeElapsedMS: ms(finished.Sub(nativeReceived)), ExecutionComplete: true}
	assignment := &serving.Assignment{Node: serving.NodeReference{Name: "node", UID: "node-uid"}, Instance: "i1", Profile: "p1", DispatchedAt: received}
	queuedLine := serving.RequestEvent{Kind: "backend_queued", At: nativeReceived.Add(ingress)}
	runningLine := serving.RequestEvent{Kind: "backend_running", At: started}
	exchange := serving.RequestEvent{Kind: "backend_finished", At: received.Add(25 * time.Millisecond),
		ElapsedNanos: int64(25 * time.Millisecond), NativeProgress: &record, ExecutionComplete: true}
	unrun := serving.RequestEvent{Kind: "backend_finished", At: received.Add(time.Millisecond), ElapsedNanos: int64(time.Millisecond),
		NativeProgress: &serving.BackendProgress{Phase: "finished", At: finished, QueueMS: 3, NativeElapsedMS: 3}}
	send := func(id string, events ...serving.RequestEvent) {
		for _, e := range events {
			e.RequestID, e.WorkloadUID, e.Definition, e.ReceivedAt = id, d.UID, d.Identity(), received
			if err := observationLog.RequestEvent(e); err != nil {
				t.Fatal(err)
			}
		}
	}
	runs := map[string][]serving.RequestEvent{
		"logged":    {queuedLine, runningLine, exchange},
		"exchanged": {exchange},
		"lateLines": {exchange, queuedLine, runningLine},
		"unrun":     {unrun},
	}
	for id, events := range runs {
		send(id, serving.RequestEvent{Kind: "received", At: received}, serving.RequestEvent{Kind: serving.RequestRowAssigned, At: received, Assignment: assignment})
		send(id, events...)
		if err := observationLog.RequestClosed(id, serving.RequestTimings{}); err != nil {
			t.Fatal(err)
		}
		send(id, queuedLine, runningLine) // after release: no open row
	}
	result, err := observationLog.Query(context.Background(), d.UID, received, received.Add(time.Second), nil, nil, 0, "", "")
	if err != nil || len(result.Requests) != len(runs) {
		t.Fatalf("final rows: %+v %v", result, err)
	}
	rows := map[string]serving.RequestRow{}
	for _, row := range result.Requests {
		rows[row.RequestID] = row
	}
	logged, exchanged, late := rows["logged"], rows["exchanged"], rows["lateLines"]
	if exchanged.QueuedNanos == nil || exchanged.RunningNanos == nil ||
		*exchanged.QueuedNanos != *logged.QueuedNanos-int64(ingress) || *exchanged.RunningNanos != *logged.RunningNanos {
		t.Fatalf("exchange-settled stages %v/%v, log %d/%d", exchanged.QueuedNanos, exchanged.RunningNanos, *logged.QueuedNanos, *logged.RunningNanos)
	}
	if *logged.QueuedNanos != int64(nativeReceived.Add(ingress).Sub(received)) || *logged.RunningNanos != int64(started.Sub(received)) {
		t.Fatalf("log stages %d/%d", *logged.QueuedNanos, *logged.RunningNanos)
	}
	if late.QueuedNanos == nil || late.RunningNanos == nil ||
		*late.QueuedNanos != *logged.QueuedNanos || *late.RunningNanos != *logged.RunningNanos {
		t.Fatalf("lines folded after the finished event lost: %v/%v", late.QueuedNanos, late.RunningNanos)
	}
	if unrunRow := rows["unrun"]; unrunRow.RunningNanos != nil || unrunRow.QueuedNanos != nil {
		t.Fatal("unrun request got native stages")
	}
}

func TestObservationLogCohortsSurviveRestartAndRegistration(t *testing.T) {
	ctx := context.Background()
	config := ObservationLogConfig{Directory: t.TempDir(), Store: "evidence", Retention: 2 * time.Hour, Writer: &observationArchive{directory: t.TempDir()}}
	observationLog, err := NewObservationLog(config)
	if err != nil {
		t.Fatal(err)
	}
	first := &serving.Definition{Name: "same-name", UID: "old-uid", Generation: 1, SLO: serving.SLO{Percentile: 95, TargetLatency: time.Second}}
	changed := &serving.Definition{Name: "same-name", UID: "old-uid", Generation: 2, SLO: serving.SLO{Percentile: 99, TargetLatency: 2 * time.Second}}
	replacement := &serving.Definition{Name: "same-name", UID: "new-uid", Generation: 1, SLO: first.SLO}
	for _, d := range []*serving.Definition{first, changed, replacement} {
		if err := observationLog.DefinitionRecord(d); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	appendEvent := func(id string, d *serving.Definition, kind, outcome string, elapsed int64) {
		t.Helper()
		if err := observationLog.RequestEvent(serving.RequestEvent{RequestID: id, WorkloadName: d.Name, WorkloadUID: d.UID, Definition: d.Identity(), Kind: kind, Outcome: outcome, At: now.Add(time.Duration(elapsed)), ReceivedAt: now, ElapsedNanos: elapsed}); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent("finished", first, "received", "", 0)
	appendEvent("finished", first, "accepted", "", 0)
	appendEvent("finished", first, "response_finished", outcomeCompleted, 100)
	appendEvent("finished", first, "backend_finished", "error", 200)
	appendEvent("unfinished", changed, "received", "", 0)
	appendEvent("unfinished", changed, "accepted", "", 0)
	appendEvent("unfinished", changed, "backend_finished", outcomeCompleted, 300)
	appendEvent("unfinished", changed, "response_finished", "incomplete", 350)
	appendEvent("delivery", first, "received", "", 0)
	appendEvent("delivery", first, "response_finished", outcomeDeliveryFailed, 250)
	appendEvent(outcomeCanceled, first, "received", "", 0)
	appendEvent(outcomeCanceled, first, "accepted", "", 0)
	appendEvent(outcomeCanceled, first, "response_finished", outcomeCanceled, 500)
	appendEvent("new", replacement, "received", "", 0)
	appendEvent("new", replacement, "response_finished", outcomeCompleted, 999)
	for _, id := range []string{"finished", "unfinished", "delivery", outcomeCanceled, "new"} {
		if err := observationLog.RequestClosed(id, serving.RequestTimings{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := observationLog.ManagementEvent(serving.ManagementEvent{WorkloadUID: first.UID, Kind: "delete", Phase: "applied", Before: changed, At: now}); err != nil {
		t.Fatal(err)
	}
	checkObservationLogCohortPopulation(t, observationLog, first, changed, now)
	restored, err := NewObservationLog(config)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := restored.Query(context.Background(), first.UID, now, now.Add(time.Second), []string{changed.Identity()}, []string{"incomplete"}, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if selected.Total != 1 || selected.Selected != 1 || len(selected.Management) != 1 || selected.Cohorts[0].QuantileNanos != nil {
		t.Fatalf("restart/filter changed facts: %+v", selected)
	}
	newUID, err := restored.Query(context.Background(), replacement.UID, now, now.Add(time.Second), nil, nil, 0, "", "")
	if err != nil || newUID.Total != 1 {
		t.Fatalf("registration mixed UID: %+v %v", newUID, err)
	}
	empty, err := restored.Query(context.Background(), first.UID, now.Add(time.Second), now.Add(2*time.Second), nil, nil, 0, "", "")
	if err != nil || empty.Total != 0 {
		t.Fatalf("empty interval: %+v %v", empty, err)
	}
	if err := restored.Close(ctx); err != nil {
		t.Fatal(err)
	}
	config.Definitions = []string{first.Identity()}
	config.Outcomes = []string{outcomeCompleted}
	configured, err := NewObservationLog(config)
	if err != nil {
		t.Fatal(err)
	}
	defaultSelection, err := configured.Query(context.Background(), first.UID, now, now.Add(time.Second), nil, nil, 0, "", "")
	if err != nil || defaultSelection.Total != 3 || defaultSelection.Selected != 1 || len(defaultSelection.Cohorts) != 1 || defaultSelection.Cohorts[0].SampleCount != 1 || defaultSelection.Cohorts[0].QuantileNanos == nil || *defaultSelection.Cohorts[0].QuantileNanos != 100 {
		t.Fatalf("configured population ignored or invalid outcomes entered latency: %+v %v", defaultSelection, err)
	}
	if err := configured.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func checkObservationLogCohortPopulation(t *testing.T, observationLog *ObservationLog, first, changed *serving.Definition, now time.Time) {
	t.Helper()
	before, err := observationLog.Query(context.Background(), first.UID, now, now.Add(time.Second), nil, nil, 1, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if before.Total != 4 || before.Selected != 4 ||
		before.Outcomes["incomplete"] != 1 || before.Outcomes[outcomeCompleted] != 1 ||
		before.Outcomes[outcomeDeliveryFailed] != 1 || before.Outcomes[outcomeCanceled] != 1 ||
		len(before.Requests) != 1 || before.NextCursor == "" || len(before.Cohorts) != 2 {
		t.Fatalf("unexpected accounting: %+v", before)
	}
	for _, c := range before.Cohorts {
		if c.Definition == changed.Identity() && (c.SampleCount != 0 || c.QuantileNanos != nil) {
			t.Fatalf("invented incomplete latency: %+v", c)
		}
		if c.Definition == first.Identity() &&
			(c.SampleCount != 1 || c.QuantileNanos == nil || *c.QuantileNanos != 100) {
			t.Fatalf("wrong response population: %+v", c)
		}
	}
	if err := observationLog.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRequestFinalAfterTwoMinutesIsFoundByQuery(t *testing.T) {
	observationLog, clock := clockedObservationLog(t, ObservationLogConfig{}, observationTestHour)
	received := observationTestHour.Add(time.Second)
	assignment := &serving.Assignment{Node: serving.NodeReference{Name: "node", UID: "node-uid"}, Instance: "i1", Profile: "p1", DispatchedAt: received}
	for _, kind := range []string{"received", "accepted", serving.RequestRowAssigned} {
		if err := observationLog.RequestEvent(serving.RequestEvent{RequestID: "late", WorkloadUID: "uid", Kind: kind, At: received, ReceivedAt: received, Assignment: assignment}); err != nil {
			t.Fatal(err)
		}
	}
	clock.set(received.Add(2 * time.Minute))
	if err := observationLog.RequestEvent(serving.RequestEvent{RequestID: "late", Kind: "response_finished", At: clock.now(), ReceivedAt: received, ElapsedNanos: int64(2 * time.Minute), Outcome: outcomeCompleted}); err != nil {
		t.Fatal(err)
	}
	if err := observationLog.RequestClosed("late", serving.RequestTimings{}); err != nil {
		t.Fatal(err)
	}
	result, err := observationLog.Query(context.Background(), "uid", received, received.Add(time.Second), nil, nil, 0, "", "")
	if err != nil || len(result.Requests) != 1 || result.Requests[0].Kind != serving.RequestRowFinal || result.Outcomes[outcomeCompleted] != 1 {
		t.Fatalf("late final row missed: %+v %v", result, err)
	}
}

func TestLoadWindowCountsAssignedAndFinalRequestOnce(t *testing.T) {
	observationLog, _ := clockedObservationLog(t, ObservationLogConfig{}, observationTestHour)
	received := observationTestHour.Add(time.Second)
	assignment := &serving.Assignment{Node: serving.NodeReference{Name: "node", UID: "node-uid"}, Instance: "i1", Profile: "p1", DispatchedAt: received.Add(time.Millisecond)}
	for _, e := range []serving.RequestEvent{
		{Kind: "received", At: received},
		{Kind: "validated", At: received},
		{Kind: "accepted", At: received},
		{Kind: serving.RequestRowAssigned, At: received.Add(time.Millisecond), Assignment: assignment},
		{Kind: "response_finished", At: received.Add(2 * time.Millisecond), ElapsedNanos: int64(2 * time.Millisecond), Outcome: outcomeCompleted},
	} {
		e.RequestID, e.WorkloadUID, e.ReceivedAt = restoredRequest, "uid", received
		if err := observationLog.RequestEvent(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := observationLog.RequestClosed(restoredRequest, serving.RequestTimings{}); err != nil {
		t.Fatal(err)
	}
	if err := observationLog.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rows := readRequestRows(t, observationLog.config.Directory); len(rows) != 2 {
		t.Fatalf("assigned and final rows: %+v", rows)
	}
	load, err := observationLog.LoadWindow(context.Background(), received, received.Add(time.Second))
	if err != nil || len(load.Arrivals) != 1 || len(load.Workloads) != 1 || load.Workloads[0].Received != 1 ||
		load.Workloads[0].Accepted != 1 || load.Workloads[0].Assigned != 1 || load.Workloads[0].Completed != 1 || load.Workloads[0].Instances["i1"] != 1 {
		t.Fatalf("load counted a request twice: %+v %v", load, err)
	}
	arrivals := load.Arrivals
	if err != nil || len(arrivals) != 1 || !arrivals[0].Accepted || !arrivals[0].Compute || arrivals[0].Outcome != outcomeCompleted {
		t.Fatalf("arrivals: %+v %v", arrivals, err)
	}
}

func TestBackendProgressForUnknownRequestWritesNothing(t *testing.T) {
	observationLog, _ := clockedObservationLog(t, ObservationLogConfig{}, observationTestHour)
	// A native log read again after the request closed.
	for _, kind := range []string{"received", "response_finished"} {
		if err := observationLog.RequestEvent(serving.RequestEvent{RequestID: "settled", WorkloadUID: "uid", Kind: kind, At: observationTestHour, Outcome: "rejected"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := observationLog.RequestClosed("settled", serving.RequestTimings{}); err != nil {
		t.Fatal(err)
	}
	if err := observationLog.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"backend_queued", "backend_running", "backend_finished"} {
		if err := observationLog.RequestEvent(serving.RequestEvent{RequestID: "settled", WorkloadUID: "uid", Kind: kind, At: observationTestHour}); err != nil {
			t.Fatal(err)
		}
	}
	if err := observationLog.RequestClosed("settled", serving.RequestTimings{}); err != nil {
		t.Fatal(err)
	}
	if err := observationLog.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rows := readRequestRows(t, observationLog.config.Directory); len(rows) != 1 || rows[0].QueuedNanos != nil {
		t.Fatalf("unknown request progress wrote rows: %+v", rows)
	}
}

// Scale: a profile with 19 evidence references, as in the E1 assignment.
func TestRequestRowsStayUnderBudgetWithNineteenEvidenceReferences(t *testing.T) {
	observationLog, _ := clockedObservationLog(t, ObservationLogConfig{}, observationTestHour)
	_, snapshot := schedulerFixture()
	profile := *snapshot.Instances[0].Profile
	profile.Evidence = make([]evidencestore.ObjectIdentity, 19)
	for index := range profile.Evidence {
		profile.Evidence[index] = evidencestore.ObjectIdentity{Store: "evidence", Key: "profiling/runs/node-a/0123456789abcdef/raw/trial-" + strings.Repeat("0", 2) + string(rune('a'+index)) + ".json", Size: 123456}
	}
	d := snapshot.Workloads[0]
	if err := observationLog.DefinitionRecord(d); err != nil {
		t.Fatal(err)
	}
	received := observationTestHour.Add(time.Second)
	at := func(ms int) time.Time { return received.Add(time.Duration(ms) * time.Millisecond) }
	assignment := &serving.Assignment{Node: serving.NodeReference{Name: "edge-node-a", UID: "6f1c8f0e-3b8a-4c6f-9d55-1c2b3a4d5e6f"}, Instance: "pool-6f1c8f0e-instance-0", Profile: profile.ID, DispatchedAt: at(2), ProfileBody: &profile}
	native := &serving.BackendProgress{Phase: "finished", BatchID: 123456, BatchSize: 4, QueueMS: 12.345, ServiceMS: 45.678, BackendMS: 50.123, PreprocessMS: 3.21, PostprocessMS: 1.23, NativeElapsedMS: 61.234, DecisionID: "decision-20261020T100000.123456789Z", ExecutionComplete: true}
	for _, e := range []serving.RequestEvent{
		{Kind: "received", At: received},
		{Kind: "validated", At: at(1)},
		{Kind: "accepted", At: at(1)},
		{Kind: serving.RequestRowAssigned, At: at(2), Assignment: assignment},
		{Kind: "backend_queued", At: at(3), NativeProgress: native},
		{Kind: "backend_running", At: at(20), NativeProgress: native},
		{Kind: "backend_finished", At: at(70), NativeProgress: native, ExecutionComplete: true},
		{Kind: "backend_exchange_finished", At: at(75), Outcome: outcomeCompleted, ClientSpanNanos: 74123456},
		{Kind: "response_finished", At: at(76), Outcome: outcomeCompleted},
	} {
		e.RequestID, e.WorkloadUID, e.Definition, e.ReceivedAt, e.LifetimeNanos = "0123456789abcdef0123456789abcdef", d.UID, d.Identity(), received, int64(time.Second)
		e.Assignment = assignment
		if err := observationLog.RequestEvent(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := observationLog.RequestClosed("0123456789abcdef0123456789abcdef", serving.RequestTimings{}); err != nil {
		t.Fatal(err)
	}
	if err := observationLog.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	sizes := map[string]int{}
	total := 0
	for _, row := range readRequestRows(t, observationLog.config.Directory) {
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		sizes[row.Kind] = len(data) + 1
		total += len(data) + 1
	}
	t.Logf("request row bytes: assigned %d final %d total %d", sizes[serving.RequestRowAssigned], sizes[serving.RequestRowFinal], total)
	if total > 1536 {
		t.Fatalf("request rows %d bytes exceed 1.5 KB", total)
	}
}

// Startup reads only the root definitions and the retained hours; older
// stores under the directory, such as v1alpha4 windows, are never opened.
func TestObservationStartupIgnoresOtherHistory(t *testing.T) {
	directory := t.TempDir()
	window := filepath.Join(directory, "20261019T000000.000000000Z-old")
	if err := os.MkdirAll(window, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"metadata.json", "requests.jsonl", "scheduler.jsonl"} {
		if err := os.WriteFile(filepath.Join(window, name), []byte("not json\n"), 0000); err != nil {
			t.Fatal(err)
		}
	}
	observationLog, err := NewObservationLog(ObservationLogConfig{Directory: directory, Store: "evidence", Retention: 2 * time.Hour, Writer: &observationArchive{directory: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	if err := observationLog.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

type discardObservationArchive struct{ bytes int64 }

func (a *discardObservationArchive) Stat(context.Context, evidencestore.ObjectLocation) (evidencestore.ObjectIdentity, error) {
	return evidencestore.ObjectIdentity{}, evidencestore.ErrNotFound
}

func (a *discardObservationArchive) StreamImmutable(_ context.Context, _ evidencestore.ObjectLocation, produce func(io.Writer) error) (evidencestore.Receipt, error) {
	return evidencestore.Receipt{}, produce(a)
}

func (a *discardObservationArchive) Write(data []byte) (int, error) {
	a.bytes += int64(len(data))
	return len(data), nil
}

// The hourly archive streams gzip directly, without a scratch file or a
// complete compressed hour in process memory.
func TestObservationArchiveStreamsLargeHour(t *testing.T) {
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	archive := &discardObservationArchive{}
	observationLog, _ := clockedObservationLog(t, ObservationLogConfig{Writer: archive}, observationTestHour.Add(3*time.Hour))
	data := make([]byte, 8<<20)
	rand.New(rand.NewSource(1)).Read(data)
	if err := os.MkdirAll(filepath.Join(observationLog.root, "20261020T10"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(observationLog.root, "20261020T10", "requests.00.jsonl"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := observationLog.upload(context.Background(), observationTestHour, "requests"); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 4<<20 {
		t.Fatalf("archive of an 8 MiB hour allocated %d bytes", allocated)
	}
	if archive.bytes < 1<<20 {
		t.Fatalf("archive sent only %d bytes", archive.bytes)
	}
	if left, _ := os.ReadDir(scratch); len(left) != 0 {
		t.Fatalf("archive left staging files: %v", left)
	}
}

// Archives do not depend on scratch availability.
func TestObservationArchiveWithoutScratch(t *testing.T) {
	ctx := context.Background()
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	archive := &observationArchive{directory: t.TempDir()}
	observationLog, clock := clockedObservationLog(t, ObservationLogConfig{Writer: archive}, observationTestHour)
	seedObservationMinutes(t, observationLog, clock, observationTestHour.Add(10*time.Second), observationTestHour.Add(time.Minute+10*time.Second))
	hour := filepath.Join(observationLog.root, "20261020T10")
	clock.set(observationTestHour.Add(2*time.Hour + time.Minute))
	if err := observationLog.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(hour); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("archived hour was kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(archive.directory, observationArchivePrefix+"20261020T10", "requests.jsonl.gz")); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogRetainsReferencedBodiesWithinHour(t *testing.T) {
	log, clock := clockedObservationLog(t, ObservationLogConfig{}, observationTestHour)
	clock.set(observationTestHour.Add(time.Minute))
	profiles := []*serving.Profile{
		{ID: "p", NodeName: "node"},
		{ID: "p", NodeName: "node"},
		{ID: "p", NodeName: "updated-node"},
	}
	for index, profile := range profiles {
		if err := log.RequestEvent(serving.RequestEvent{RequestID: string(rune('a' + index)), Kind: serving.RequestRowAssigned, At: clock.now(),
			Assignment: &serving.Assignment{Instance: "physical", Profile: profile.ID, ProfileBody: profile, DispatchedAt: clock.now()}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	names, err := filepath.Glob(filepath.Join(log.root, "20261020T10", "catalog.*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var bodies []serving.Profile
	for _, name := range names {
		if err := scanObservationFile(name, func(raw []byte) error {
			var row CatalogRow
			if err := json.Unmarshal(raw, &row); err != nil {
				return err
			}
			if row.Kind == observationProfileCatalog {
				var profile serving.Profile
				if err := json.Unmarshal(row.Body, &profile); err != nil {
					return err
				}
				bodies = append(bodies, profile)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(bodies) != 2 || bodies[0].NodeName != "node" || bodies[1].NodeName != "updated-node" {
		t.Fatalf("referenced catalog bodies: %+v", bodies)
	}
}
