package erasure

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFenceAnswersOnlyFromARecentList(t *testing.T) {
	now, failure := time.Now(), error(nil)
	fence := &Fence{now: func() time.Time { return now }, list: func(context.Context) ([]string, error) { return []string{"ABCD"}, failure }}
	if _, err := fence.Erased("abcd"); !errors.Is(err, ErrFenceUnknown) {
		t.Fatalf("before the first list: %v", err)
	}
	if err := fence.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	for tenant, want := range map[string]bool{"abcd": true, "other": false} {
		if got, err := fence.Erased(tenant); err != nil || got != want {
			t.Errorf("%s: erased = %v, %v; want %v", tenant, got, err, want)
		}
	}
	now, failure = now.Add(fenceStale), errors.New("offline")
	if err := fence.refresh(t.Context()); err == nil {
		t.Fatal("the refresh must fail")
	}
	if got, err := fence.Erased("abcd"); err != nil || !got {
		t.Errorf("within the limit: %v, %v", got, err)
	}
	now = now.Add(time.Second)
	if _, err := fence.Erased("other"); !errors.Is(err, ErrFenceUnknown) {
		t.Errorf("after the limit: %v, want ErrFenceUnknown", err)
	}
}
