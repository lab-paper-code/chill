// Command observation-gc deletes completed observation archives under explicit filesystem pressure policy.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lab-paper-code/chill/internal/evidencestore/s3"
)

func main() {
	configPath := flag.String("config", "", "required JSON pressure and retention policy file")
	storeName := flag.String("store-name", os.Getenv("CHILL_EVIDENCE_STORE"), "logical evidence store name")
	endpoint := flag.String("store-endpoint", os.Getenv("CHILL_EVIDENCE_ENDPOINT"), "S3-compatible endpoint")
	bucket := flag.String("store-bucket", os.Getenv("CHILL_EVIDENCE_BUCKET"), "evidence bucket")
	region := flag.String("store-region", os.Getenv("CHILL_EVIDENCE_REGION"), "evidence region")
	timeout := flag.Duration("timeout", 0, "required positive timeout for the entire operation")
	flag.Parse()
	if err := execute(*configPath, *timeout, s3.Config{
		LogicalStore: *storeName, Endpoint: *endpoint, Bucket: *bucket, Region: *region,
		AccessKeyID: os.Getenv("AWS_ACCESS_KEY_ID"), SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
		SessionToken: os.Getenv("AWS_SESSION_TOKEN"),
	}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func execute(configPath string, timeout time.Duration, storeConfig s3.Config) error {
	if flag.NArg() != 0 {
		return errors.New("positional arguments are not supported")
	}
	if configPath == "" || timeout <= 0 {
		return errors.New("--config and positive --timeout are required")
	}
	file, err := os.Open(configPath)
	if err != nil {
		return fmt.Errorf("open GC config: %w", err)
	}
	cfg, decodeErr := decodeConfig(file)
	if err := errors.Join(decodeErr, file.Close()); err != nil {
		return fmt.Errorf("read GC config: %w", err)
	}
	store, err := s3.New(storeConfig)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return collect(ctx, cfg, store, filesystemUsage, time.Now().UTC(), os.Stdout)
}
