package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/lab-paper-code/chill/internal/evidencestore"
)

const archiveHourLayout = "20060102T15"

type config struct {
	MountPath            string   `json:"mountPath"`
	HighWatermarkPercent float64  `json:"highWatermarkPercent"`
	LowWatermarkPercent  float64  `json:"lowWatermarkPercent"`
	MinimumAge           string   `json:"minimumAge"`
	Prefixes             []string `json:"prefixes"`
	CompletionMarker     string   `json:"completionMarker"`
	minimumAge           time.Duration
}

func decodeConfig(reader io.Reader) (config, error) {
	var cfg config
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return cfg, errors.New("exactly one JSON config object is required")
	}
	err := cfg.validate()
	return cfg, err
}

func (c *config) validate() error {
	if !filepath.IsAbs(c.MountPath) || strings.TrimSpace(c.MountPath) != c.MountPath {
		return errors.New("mountPath must be an absolute filesystem path")
	}
	low, high := c.LowWatermarkPercent, c.HighWatermarkPercent
	if math.IsNaN(low) || math.IsNaN(high) || math.IsInf(low, 0) || math.IsInf(high, 0) ||
		!(0 < low && low < high && high < 100) {
		return errors.New("watermarks must be finite and satisfy 0 < lowWatermarkPercent < highWatermarkPercent < 100")
	}
	age, err := time.ParseDuration(c.MinimumAge)
	if err != nil || age <= 0 {
		return errors.New("minimumAge must be a positive Go duration")
	}
	c.minimumAge = age
	if len(c.Prefixes) == 0 {
		return errors.New("prefixes must be explicitly configured")
	}
	for i, prefix := range c.Prefixes {
		if prefix == "" || strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "\\") ||
			strings.TrimSpace(prefix) != prefix || path.Clean(prefix)+"/" != prefix || path.Clean(prefix) == "." {
			return fmt.Errorf("prefix %q must be a non-root canonical slash-terminated object prefix", prefix)
		}
		for _, component := range strings.Split(strings.TrimSuffix(prefix, "/"), "/") {
			if component == ".." {
				return fmt.Errorf("prefix %q must not contain path traversal", prefix)
			}
		}
		for _, other := range c.Prefixes[:i] {
			if strings.HasPrefix(prefix, other) || strings.HasPrefix(other, prefix) {
				return fmt.Errorf("prefixes %q and %q overlap", prefix, other)
			}
		}
	}
	marker := c.CompletionMarker
	if marker == "" || marker == "." || marker == ".." || strings.ContainsAny(marker, "/\\") ||
		strings.TrimSpace(marker) != marker {
		return errors.New("completionMarker must be a nonempty single path component other than '.' or '..'")
	}
	return nil
}

func filesystemUsage(mountPath string) (float64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(mountPath, &stat); err != nil {
		return 0, err
	}
	return usagePercent(stat)
}

func usagePercent(stat syscall.Statfs_t) (float64, error) {
	if stat.Blocks == 0 || stat.Bavail > stat.Blocks {
		return 0, errors.New("filesystem has zero or invalid block counts")
	}
	// Unavailable blocks include reserved space that this process cannot reclaim.
	return 100 * (float64(stat.Blocks-stat.Bavail) / float64(stat.Blocks)), nil
}

type archiveStore interface {
	List(context.Context, string) ([]evidencestore.ObjectIdentity, error)
	Delete(context.Context, evidencestore.ObjectLocation) error
}

type hourGroup struct {
	key     string
	hour    time.Time
	objects []evidencestore.ObjectLocation
	marker  evidencestore.ObjectLocation
	unsafe  bool
}

func candidates(ctx context.Context, cfg config, store archiveStore, now time.Time) ([]*hourGroup, error) {
	var eligible []*hourGroup
	for _, prefix := range cfg.Prefixes {
		objects, err := store.List(ctx, prefix)
		if err != nil {
			return nil, fmt.Errorf("list archive prefix %q: %w", prefix, err)
		}
		groups := make(map[string]*hourGroup)
		for _, object := range objects {
			if !strings.HasPrefix(object.Key, prefix) {
				continue
			}
			hourName, name, found := strings.Cut(strings.TrimPrefix(object.Key, prefix), "/")
			if !found || len(hourName) != len(archiveHourLayout) {
				continue
			}
			hour, err := time.Parse(archiveHourLayout, hourName)
			if err != nil || hour.Add(time.Hour).Add(cfg.minimumAge).After(now) {
				continue
			}
			group := groups[hourName]
			if group == nil {
				group = &hourGroup{key: prefix + hourName + "/", hour: hour}
				groups[hourName] = group
			}
			switch {
			case name == cfg.CompletionMarker:
				if object.Size <= 0 {
					group.unsafe = true
				}
				group.marker = object.Location()
			case strings.ContainsAny(name, "/\\") || !strings.HasSuffix(name, ".jsonl.gz") || len(name) == len(".jsonl.gz"):
				group.unsafe = true
			default:
				group.objects = append(group.objects, object.Location())
			}
		}
		for _, group := range groups {
			if group.marker.Key != "" && !group.unsafe {
				eligible = append(eligible, group)
			}
		}
	}
	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].hour.Equal(eligible[j].hour) {
			return eligible[i].key < eligible[j].key
		}
		return eligible[i].hour.Before(eligible[j].hour)
	})
	return eligible, nil
}

type pressureSummary struct {
	Event                string   `json:"event"`
	MountPath            string   `json:"mountPath"`
	BeforePercent        *float64 `json:"beforePercent,omitempty"`
	AfterPercent         *float64 `json:"afterPercent,omitempty"`
	HighWatermarkPercent float64  `json:"highWatermarkPercent"`
	LowWatermarkPercent  float64  `json:"lowWatermarkPercent"`
	DeletedGroups        int      `json:"deletedGroups"`
	Status               string   `json:"status"`
	Error                string   `json:"error,omitempty"`
}

func collect(
	ctx context.Context, cfg config, store archiveStore, usage func(string) (float64, error),
	now time.Time, output io.Writer,
) (resultErr error) {
	logger := json.NewEncoder(output)
	summary := pressureSummary{
		Event: "archive_gc_summary", MountPath: cfg.MountPath,
		HighWatermarkPercent: cfg.HighWatermarkPercent, LowWatermarkPercent: cfg.LowWatermarkPercent,
	}
	defer func() {
		if resultErr != nil {
			summary.Status = "error"
			summary.Error = resultErr.Error()
		}
		resultErr = errors.Join(resultErr, logger.Encode(summary))
	}()
	before, err := usage(cfg.MountPath)
	if err != nil {
		return fmt.Errorf("read filesystem pressure: %w", err)
	}
	summary.BeforePercent, summary.AfterPercent = &before, &before
	if before < cfg.HighWatermarkPercent {
		summary.Status = "below_high_watermark"
		return nil
	}
	groups, err := candidates(ctx, cfg, store, now)
	if err != nil {
		return err
	}
	for _, group := range groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		summary.AfterPercent = nil
		for _, object := range group.objects {
			if err := store.Delete(ctx, object); err != nil {
				return fmt.Errorf("delete archive object %q (completion marker retained): %w", object.Key, err)
			}
		}
		if err := store.Delete(ctx, group.marker); err != nil {
			return fmt.Errorf("delete archive completion marker %q: %w", group.marker.Key, err)
		}
		summary.DeletedGroups++
		after, pressureErr := usage(cfg.MountPath)
		if pressureErr == nil {
			summary.AfterPercent = &after
		}
		if err := logger.Encode(struct {
			Event   string `json:"event"`
			Prefix  string `json:"prefix"`
			Hour    string `json:"hour"`
			Objects int    `json:"objects"`
		}{"archive_group_deleted", group.key, group.hour.Format(archiveHourLayout), len(group.objects) + 1}); err != nil {
			return fmt.Errorf("log deleted archive group: %w", err)
		}
		if pressureErr != nil {
			return fmt.Errorf("read filesystem pressure after deleting %q: %w", group.key, pressureErr)
		}
		if after <= cfg.LowWatermarkPercent {
			summary.Status = "low_watermark_reached"
			return nil
		}
	}
	return fmt.Errorf(
		"insufficient safe archives: filesystem usage before=%.2f%% after=%.2f%% exceeds lowWatermark=%.2f%%",
		before, *summary.AfterPercent, cfg.LowWatermarkPercent,
	)
}
