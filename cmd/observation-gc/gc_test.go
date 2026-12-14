package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lab-paper-code/chill/internal/evidencestore"
	"github.com/lab-paper-code/chill/internal/serving"
	"github.com/lab-paper-code/chill/internal/serving/observation"
)

var testNow = time.Date(2026, time.December, 14, 12, 0, 0, 0, time.UTC)

const testPrefix = "serving/observations.v1/"

type fakeStore struct {
	objects     map[string]evidencestore.ObjectIdentity
	listed      []string
	deleted     []string
	listErr     error
	failKey     string
	extra       []evidencestore.ObjectIdentity
	puts        []string
	afterDelete func(string)
}

func newFakeStore() *fakeStore {
	return &fakeStore{objects: make(map[string]evidencestore.ObjectIdentity)}
}

func (s *fakeStore) Stat(ctx context.Context, location evidencestore.ObjectLocation) (evidencestore.ObjectIdentity, error) {
	if err := ctx.Err(); err != nil {
		return evidencestore.ObjectIdentity{}, err
	}
	object, found := s.objects[location.Key]
	if !found {
		return evidencestore.ObjectIdentity{}, evidencestore.ErrNotFound
	}
	return object, nil
}

func (s *fakeStore) StreamImmutable(ctx context.Context, location evidencestore.ObjectLocation, produce func(io.Writer) error) (evidencestore.Receipt, error) {
	if err := ctx.Err(); err != nil {
		return evidencestore.Receipt{}, err
	}
	var content bytes.Buffer
	if err := produce(&content); err != nil {
		return evidencestore.Receipt{}, err
	}
	s.puts = append(s.puts, location.Key)
	object, found := s.objects[location.Key]
	outcome := evidencestore.CreateOutcomeExisting
	if !found {
		object = evidencestore.ObjectIdentity{Store: location.Store, Key: location.Key, Size: int64(content.Len())}
		s.objects[location.Key] = object
		outcome = evidencestore.CreateOutcomeCreated
	}
	return evidencestore.Receipt{SchemaVersion: evidencestore.ReceiptSchemaVersion, Object: object, Outcome: outcome}, nil
}

func (s *fakeStore) List(_ context.Context, prefix string) ([]evidencestore.ObjectIdentity, error) {
	s.listed = append(s.listed, prefix)
	if s.listErr != nil {
		return nil, s.listErr
	}
	objects := append([]evidencestore.ObjectIdentity(nil), s.extra...)
	for key, object := range s.objects {
		if strings.HasPrefix(key, prefix) {
			objects = append(objects, object)
		}
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })
	return objects, nil
}

func (s *fakeStore) Delete(_ context.Context, object evidencestore.ObjectLocation) error {
	s.deleted = append(s.deleted, object.Key)
	if object.Key == s.failKey {
		return errors.New("delete failed")
	}
	delete(s.objects, object.Key)
	if s.afterDelete != nil {
		s.afterDelete(object.Key)
	}
	return nil
}

func (s *fakeStore) add(key string, size int64) {
	s.objects[key] = evidencestore.ObjectIdentity{Store: "test", Key: key, Size: size}
}

func (s *fakeStore) hour(prefix, hour string, marked bool) string {
	key := prefix + hour + "/"
	s.add(key+"a.jsonl.gz", 100)
	s.add(key+"b.jsonl.gz", 200)
	if marked {
		s.add(key+"_complete", 1)
	}
	return key
}

func validConfig(t *testing.T) config {
	t.Helper()
	cfg := config{
		MountPath: "/archive", HighWatermarkPercent: 90, LowWatermarkPercent: 70,
		MinimumAge: "2h", Prefixes: []string{testPrefix}, CompletionMarker: "_complete",
	}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func usageSequence(t *testing.T, values ...float64) func(string) (float64, error) {
	t.Helper()
	index := 0
	return func(mountPath string) (float64, error) {
		t.Helper()
		if mountPath != "/archive" || index >= len(values) {
			t.Fatalf("unexpected pressure read %d for %q", index, mountPath)
		}
		value := values[index]
		index++
		return value, nil
	}
}

func decodeEvents(t *testing.T, output *bytes.Buffer) []map[string]any {
	t.Helper()
	var events []map[string]any
	decoder := json.NewDecoder(output)
	for {
		var event map[string]any
		err := decoder.Decode(&event)
		if err == io.EOF {
			return events
		}
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
}

func TestBelowHighWatermarkDoesNotAccessStore(t *testing.T) {
	store := newFakeStore()
	store.listErr = errors.New("must not list")
	var output bytes.Buffer
	if err := collect(context.Background(), validConfig(t), store, usageSequence(t, 89.9), testNow, &output); err != nil {
		t.Fatal(err)
	}
	if len(store.listed) != 0 || len(store.deleted) != 0 {
		t.Fatalf("store accessed below high watermark: %+v", store)
	}
	events := decodeEvents(t, &output)
	if len(events) != 1 || events[0]["status"] != "below_high_watermark" || events[0]["afterPercent"] != 89.9 {
		t.Fatalf("unexpected summary: %v", events)
	}
}

func TestChronologicalDeletionAcrossPrefixesAndHysteresis(t *testing.T) {
	cfg := validConfig(t)
	cfg.Prefixes = []string{"serving/observations.z/", "serving/observations.a/"}
	store := newFakeStore()
	third := store.hour(cfg.Prefixes[0], "20261214T03", true)
	second := store.hour(cfg.Prefixes[1], "20261214T02", true)
	first := store.hour(cfg.Prefixes[0], "20261214T01", true)
	var output bytes.Buffer
	if err := collect(context.Background(), cfg, store, usageSequence(t, 90, 85, 70), testNow, &output); err != nil {
		t.Fatal(err)
	}
	want := []string{
		first + "a.jsonl.gz", first + "b.jsonl.gz",
		second + "a.jsonl.gz", second + "b.jsonl.gz",
	}
	if !reflect.DeepEqual(store.deleted, want) {
		t.Fatalf("deletion order = %v, want %v", store.deleted, want)
	}
	if _, found := store.objects[third+"_complete"]; !found {
		t.Fatal("deleted another hour after reaching low watermark")
	}
	events := decodeEvents(t, &output)
	if len(events) != 3 || events[0]["prefix"] != first || events[1]["prefix"] != second ||
		events[0]["objects"] != float64(2) || events[2]["deletedGroups"] != float64(2) ||
		events[2]["beforePercent"] != float64(90) || events[2]["afterPercent"] != float64(70) {
		t.Fatalf("unexpected deletion events: %v", events)
	}
}

func TestAgeUsesEndOfHourBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		now  time.Time
		want bool
	}{
		{"just_before", testNow.Add(-time.Nanosecond), false},
		{"exact_end_plus_age", testNow, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.hour(testPrefix, "20261214T09", true)
			groups, err := candidates(context.Background(), validConfig(t), store, tc.now)
			if err != nil || (len(groups) == 1) != tc.want {
				t.Fatalf("eligible = %v, error = %v, want eligible %v", groups, err, tc.want)
			}
		})
	}
}

func TestRecentCurrentUnmarkedAndMalformedArchivesProtected(t *testing.T) {
	store := newFakeStore()
	store.hour(testPrefix, "20261214T12", true)
	store.hour(testPrefix, "20261214T10", true)
	store.hour(testPrefix, "20261214T13", true)
	store.hour(testPrefix, "20261214T01", false)
	store.hour(testPrefix, "20260230T01", true)
	store.hour(testPrefix, "20261214T1", true)
	store.hour("profiles/", "20261214T01", true)
	store.extra = []evidencestore.ObjectIdentity{{Store: "test", Key: "experiments/20261214T01/_complete", Size: 0}}
	var output bytes.Buffer
	err := collect(context.Background(), validConfig(t), store, usageSequence(t, 95), testNow, &output)
	if err == nil || !strings.Contains(err.Error(), "insufficient safe archives") || len(store.deleted) != 0 {
		t.Fatalf("protected data changed: deleted=%v error=%v", store.deleted, err)
	}
}

func TestForeignObjectsProtectEntireHour(t *testing.T) {
	for _, name := range []string{
		"nested/a.jsonl.gz", "notes.txt", "", ".jsonl.gz", "nested/_complete", "stream\\a.jsonl.gz",
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore()
			key := store.hour(testPrefix, "20261214T01", true)
			store.add(key+name, 1)
			groups, err := candidates(context.Background(), validConfig(t), store, testNow)
			if err != nil || len(groups) != 0 {
				t.Fatalf("hour containing foreign object %q eligible: %v, %v", name, groups, err)
			}
		})
	}
}

func TestEmptyCompletionMarkerProtected(t *testing.T) {
	store := newFakeStore()
	key := store.hour(testPrefix, "20261214T01", true)
	store.add(key+"_complete", 0)
	groups, err := candidates(context.Background(), validConfig(t), store, testNow)
	if err != nil || len(groups) != 0 {
		t.Fatalf("empty completion marker eligible: %v, %v", groups, err)
	}
}

func TestDeleteFailureRetainsMarkerAndRetriesRemainingObjects(t *testing.T) {
	store := newFakeStore()
	key := store.hour(testPrefix, "20261214T01", true)
	later := store.hour(testPrefix, "20261214T02", true)
	store.failKey = key + "b.jsonl.gz"
	var output bytes.Buffer
	err := collect(context.Background(), validConfig(t), store, usageSequence(t, 95), testNow, &output)
	if err == nil || !strings.Contains(err.Error(), "completion marker retained") {
		t.Fatalf("delete failure not reported: %v", err)
	}
	if _, found := store.objects[key+"_complete"]; !found {
		t.Fatal("completion marker deleted on partial failure")
	}
	if _, found := store.objects[later+"a.jsonl.gz"]; !found {
		t.Fatal("continued deletion after failure")
	}
	events := decodeEvents(t, &output)
	if _, found := events[0]["afterPercent"]; found {
		t.Fatal("reported stale pressure as post-deletion measurement")
	}
	store.failKey = ""
	store.deleted = nil
	err = collect(context.Background(), validConfig(t), store, usageSequence(t, 94, 70), testNow, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{key + "b.jsonl.gz"}
	if !reflect.DeepEqual(store.deleted, want) {
		t.Fatalf("retry deletes = %v, want %v", store.deleted, want)
	}
}

func TestMarkerOnlyHoursAreNeverDeletedOrCounted(t *testing.T) {
	store := newFakeStore()
	key := testPrefix + "20261214T01/"
	store.add(key+"_complete", 1)
	var output bytes.Buffer
	err := collect(context.Background(), validConfig(t), store, usageSequence(t, 95), testNow, &output)
	if err == nil || !strings.Contains(err.Error(), "insufficient safe archives") {
		t.Fatalf("marker-only hour reported reclaimed space: %v", err)
	}
	if len(store.deleted) != 0 || len(store.objects) != 1 {
		t.Fatalf("permanent completion fact changed: deletes=%v objects=%v", store.deleted, store.objects)
	}
	events := decodeEvents(t, &output)
	if len(events) != 1 || events[0]["deletedGroups"] != float64(0) {
		t.Fatalf("marker-only hour counted as deletion: %v", events)
	}
}

func TestRestartDuringGCDoesNotRecreateDeletedStream(t *testing.T) {
	ctx := context.Background()
	store := newFakeStore()
	directory := t.TempDir()
	hour := testNow.Add(-4 * time.Hour)
	now := hour.Add(time.Second)
	logConfig := observation.ObservationLogConfig{
		Directory: directory, Store: "test", Writer: store,
		Retention: 24 * time.Hour, Now: func() time.Time { return now },
	}
	log, err := observation.NewObservationLog(logConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := log.ManagementEvent(serving.ManagementEvent{WorkloadUID: "workload", Kind: "apply", At: now}); err != nil {
		t.Fatal(err)
	}
	now = testNow
	if err := log.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(ctx); err != nil {
		t.Fatal(err)
	}
	var streamKey, markerKey string
	for key := range store.objects {
		if strings.HasSuffix(key, "/_complete") {
			markerKey = key
		} else {
			streamKey = key
		}
	}
	if streamKey == "" || markerKey == "" || len(store.objects) != 2 {
		t.Fatalf("expected one published stream and marker, got %v", store.objects)
	}
	rawFiles, err := filepath.Glob(filepath.Join(directory, "*", hour.Format(archiveHourLayout), "*.jsonl"))
	if err != nil || len(rawFiles) != 1 {
		t.Fatalf("local raw evidence: %v, %v", rawFiles, err)
	}
	rawBefore, err := os.ReadFile(rawFiles[0])
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := observation.NewObservationLog(logConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restarted.Close(ctx) }()
	puts := len(store.puts)
	interleaved := false
	store.afterDelete = func(key string) {
		if key != streamKey {
			return
		}
		interleaved = true
		// GC has deleted the stream, but still holds the old marker snapshot.
		// Before the fix, restart uploaded the stream here and GC removed its marker.
		if err := restarted.Flush(ctx); err != nil {
			t.Fatal(err)
		}
	}
	cfg := validConfig(t)
	cfg.Prefixes = []string{strings.TrimSuffix(markerKey, hour.Format(archiveHourLayout)+"/_complete")}
	if err := collect(ctx, cfg, store, usageSequence(t, 95, 70), testNow, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !interleaved || len(store.puts) != puts {
		t.Fatalf("restart republished during deletion: interleaved=%v puts=%v", interleaved, store.puts)
	}
	if _, found := store.objects[streamKey]; found {
		t.Fatal("deleted stream was recreated")
	}
	if _, found := store.objects[markerKey]; !found {
		t.Fatal("GC deleted the permanent completion fact")
	}
	if rawAfter, err := os.ReadFile(rawFiles[0]); err != nil || !bytes.Equal(rawBefore, rawAfter) {
		t.Fatalf("GC/restart changed local raw evidence: %q, %v", rawAfter, err)
	}
	if err := restarted.Close(ctx); err != nil {
		t.Fatal(err)
	}
	afterGC, err := observation.NewObservationLog(logConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = afterGC.Close(ctx) }()
	if err := afterGC.Flush(ctx); err != nil || len(store.puts) != puts {
		t.Fatalf("post-GC restart republished a completed hour: puts=%v error=%v", store.puts, err)
	}
}

func TestInsufficientSpaceReportsMeasuredBeforeAndAfter(t *testing.T) {
	for _, hasArchive := range []bool{false, true} {
		t.Run(map[bool]string{false: "no_candidates", true: "reclamation_pending"}[hasArchive], func(t *testing.T) {
			store := newFakeStore()
			values := []float64{95}
			if hasArchive {
				store.hour(testPrefix, "20261214T01", true)
				values = append(values, 95)
			}
			var output bytes.Buffer
			err := collect(context.Background(), validConfig(t), store, usageSequence(t, values...), testNow, &output)
			if err == nil || !strings.Contains(err.Error(), "before=95.00% after=95.00%") {
				t.Fatalf("missing measured pressure failure: %v", err)
			}
			events := decodeEvents(t, &output)
			summary := events[len(events)-1]
			if summary["status"] != "error" || summary["afterPercent"] != float64(95) {
				t.Fatalf("unexpected summary: %v", summary)
			}
		})
	}
}

func TestPressureReadFailure(t *testing.T) {
	for _, failAfterDelete := range []bool{false, true} {
		t.Run(map[bool]string{false: "initial", true: "after_delete"}[failAfterDelete], func(t *testing.T) {
			store := newFakeStore()
			store.hour(testPrefix, "20261214T01", true)
			reads := 0
			readErr := errors.New("statfs failed")
			usage := func(string) (float64, error) {
				reads++
				if failAfterDelete && reads == 1 {
					return 95, nil
				}
				return 0, readErr
			}
			var output bytes.Buffer
			err := collect(context.Background(), validConfig(t), store, usage, testNow, &output)
			if !errors.Is(err, readErr) || (!failAfterDelete && len(store.listed) != 0) {
				t.Fatalf("unexpected pressure error: %v, lists %v", err, store.listed)
			}
			events := decodeEvents(t, &output)
			if _, found := events[len(events)-1]["afterPercent"]; found {
				t.Fatal("unmeasured pressure reported after statfs failure")
			}
		})
	}
}

func TestListFailureDoesNotDelete(t *testing.T) {
	store := newFakeStore()
	store.listErr = errors.New("list failed")
	err := collect(context.Background(), validConfig(t), store, usageSequence(t, 95), testNow, io.Discard)
	if !errors.Is(err, store.listErr) || len(store.deleted) != 0 {
		t.Fatalf("list failure = %v, deletes %v", err, store.deleted)
	}
}

func TestCancelledContextDoesNotDelete(t *testing.T) {
	store := newFakeStore()
	store.hour(testPrefix, "20261214T01", true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := collect(ctx, validConfig(t), store, usageSequence(t, 95), testNow, io.Discard)
	if !errors.Is(err, context.Canceled) || len(store.deleted) != 0 {
		t.Fatalf("cancelled collection = %v, deletes %v", err, store.deleted)
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*config)
	}{
		{"missing_mount", func(c *config) { c.MountPath = "" }},
		{"relative_mount", func(c *config) { c.MountPath = "archive" }},
		{"zero_low", func(c *config) { c.LowWatermarkPercent = 0 }},
		{"equal_watermarks", func(c *config) { c.LowWatermarkPercent = c.HighWatermarkPercent }},
		{"reversed_watermarks", func(c *config) { c.LowWatermarkPercent = 95 }},
		{"high_100", func(c *config) { c.HighWatermarkPercent = 100 }},
		{"nan", func(c *config) { c.HighWatermarkPercent = math.NaN() }},
		{"infinite", func(c *config) { c.LowWatermarkPercent = math.Inf(-1) }},
		{"missing_age", func(c *config) { c.MinimumAge = "" }},
		{"zero_age", func(c *config) { c.MinimumAge = "0s" }},
		{"negative_age", func(c *config) { c.MinimumAge = "-1h" }},
		{"invalid_age", func(c *config) { c.MinimumAge = "one day" }},
		{"missing_prefixes", func(c *config) { c.Prefixes = nil }},
		{"empty_prefix", func(c *config) { c.Prefixes = []string{""} }},
		{"root_prefix", func(c *config) { c.Prefixes = []string{"/"} }},
		{"absolute_prefix", func(c *config) { c.Prefixes = []string{"/archive/"} }},
		{"missing_slash", func(c *config) { c.Prefixes = []string{"archive"} }},
		{"dot_prefix", func(c *config) { c.Prefixes = []string{"./"} }},
		{"dot_component", func(c *config) { c.Prefixes = []string{"archive/./"} }},
		{"parent_prefix", func(c *config) { c.Prefixes = []string{"../archive/"} }},
		{"traversal_prefix", func(c *config) { c.Prefixes = []string{"archive/../other/"} }},
		{"double_slash", func(c *config) { c.Prefixes = []string{"archive//"} }},
		{"backslash_prefix", func(c *config) { c.Prefixes = []string{"archive\\nested/"} }},
		{"duplicate_prefix", func(c *config) { c.Prefixes = []string{testPrefix, testPrefix} }},
		{"overlap_prefix", func(c *config) { c.Prefixes = []string{testPrefix, testPrefix + "child/"} }},
		{"reverse_overlap", func(c *config) { c.Prefixes = []string{testPrefix + "child/", testPrefix} }},
		{"missing_marker", func(c *config) { c.CompletionMarker = "" }},
		{"dot_marker", func(c *config) { c.CompletionMarker = "." }},
		{"parent_marker", func(c *config) { c.CompletionMarker = ".." }},
		{"nested_marker", func(c *config) { c.CompletionMarker = "nested/_complete" }},
		{"backslash_marker", func(c *config) { c.CompletionMarker = "nested\\_complete" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig(t)
			tc.edit(&cfg)
			if err := cfg.validate(); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}

func TestDecodeConfig(t *testing.T) {
	const valid = `{"mountPath":"/archive","highWatermarkPercent":90,"lowWatermarkPercent":70,` +
		`"minimumAge":"2h","prefixes":["serving/observations.v1/"],"completionMarker":"_complete"}`
	cfg, err := decodeConfig(strings.NewReader(valid))
	if err != nil || cfg.minimumAge != 2*time.Hour {
		t.Fatalf("config duration = %v, error = %v", cfg.minimumAge, err)
	}
	for _, input := range []string{
		"", "null", "[]", "{}", valid + " {}", valid + " trailing",
		strings.TrimSuffix(valid, "}") + `,"unexpected":true}`,
		strings.Replace(valid, `"minimumAge":"2h"`, `"minimumAge":7200`, 1),
	} {
		if _, err := decodeConfig(strings.NewReader(input)); err == nil {
			t.Errorf("invalid config accepted: %s", input)
		}
	}
}

func TestUsagePercent(t *testing.T) {
	usage, err := usagePercent(syscall.Statfs_t{Blocks: 1000, Bfree: 200, Bavail: 100})
	if err != nil || usage != 90 {
		t.Fatalf("usage = %v, error = %v", usage, err)
	}
	for _, stat := range []syscall.Statfs_t{{}, {Blocks: 100, Bavail: 101}} {
		if _, err := usagePercent(stat); err == nil {
			t.Fatalf("invalid filesystem counts accepted: %+v", stat)
		}
	}
}
