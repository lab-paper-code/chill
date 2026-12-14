package s3

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/lab-paper-code/chill/internal/evidencestore"
)

type headClient struct {
	fakeClient
	calls int
	wait  bool
}

func (c *headClient) HeadObject(ctx context.Context, input *awss3.HeadObjectInput, _ ...func(*awss3.Options)) (*awss3.HeadObjectOutput, error) {
	c.calls++
	if c.wait {
		if _, ok := ctx.Deadline(); !ok {
			return nil, errors.New("HEAD has no deadline")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &awss3.HeadObjectOutput{ContentLength: aws.Int64(42)}, nil
}
func TestStatUsesHEADAndRejectsOtherStore(t *testing.T) {
	c := &headClient{}
	store := testObjectStore(c, t.TempDir())
	location := evidencestore.ObjectLocation{Store: store.logicalStore, Key: "input"}
	object, err := store.Stat(context.Background(), location)
	if err != nil || object.Size != 42 || c.calls != 1 {
		t.Fatalf("object=%+v calls=%d error=%v", object, c.calls, err)
	}
	location.Store = "other"
	if _, err = store.Stat(context.Background(), location); err == nil || c.calls != 1 {
		t.Fatalf("foreign store reached HEAD: %v", err)
	}
}

func TestStatBoundsEachRequestAndPreservesEarlierCancellation(t *testing.T) {
	for _, parentCanceled := range []bool{false, true} {
		t.Run(map[bool]string{false: "request_timeout", true: "parent_canceled"}[parentCanceled], func(t *testing.T) {
			store := testObjectStore(&headClient{wait: true}, t.TempDir())
			store.requestTimeout = 10 * time.Millisecond
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			want := context.DeadlineExceeded
			if parentCanceled {
				cancel()
				want = context.Canceled
			}
			_, err := store.Stat(ctx, evidencestore.ObjectLocation{Store: store.logicalStore, Key: "input"})
			if !errors.Is(err, want) {
				t.Fatalf("HEAD cancellation: got %v, want %v", err, want)
			}
		})
	}
}
