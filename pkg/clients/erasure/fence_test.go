package erasure

import (
	"context"
	"errors"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type scriptedList struct {
	tenants []string
	err     error
}

func (l *scriptedList) ErasedTenants(context.Context) ([]string, error) { return l.tenants, l.err }

// The first list decides nothing before it is read, and the last one keeps
// refusing its accounts through every kind of failure.
func TestFenceKeepsTheLastList(t *testing.T) {
	logger, logged := logtest.NewNullLogger()
	list := &scriptedList{err: errors.New("offline")}
	fence := NewFence(list, logger)
	for range 3 {
		if fence.Erased("abcd") {
			t.Fatal("an account counts as erased before the first list")
		}
		if wait := fence.refresh(t.Context()); wait != fenceRetry {
			t.Errorf("retry after %s", wait)
		}
	}
	if n := len(logged.AllEntries()); n != 1 {
		t.Errorf("%d log lines for one lasting failure, want 1", n)
	}
	list.tenants, list.err = []string{"ABCD"}, nil
	fence.refresh(t.Context())
	for _, failure := range []error{nil, errors.New("offline"), status.Error(codes.Unimplemented, "older release")} {
		if failure != nil {
			list.tenants, list.err = nil, failure
			fence.refresh(t.Context())
		}
		if !fence.Erased("abcd") || fence.Erased("other") {
			t.Errorf("after %v: the last list is not in use", failure)
		}
	}
	list.err = nil
	fence.refresh(t.Context())
	if fence.Erased("abcd") {
		t.Error("the new list is not in use")
	}
}

func TestFenceSaysOnceThatCommodoreHasNoList(t *testing.T) {
	logger, logged := logtest.NewNullLogger()
	fence := NewFence(&scriptedList{err: status.Error(codes.Unimplemented, "unknown service")}, logger)
	for range 3 {
		if wait := fence.refresh(t.Context()); wait != fenceRefresh {
			t.Errorf("asked again after %s, want %s", wait, fenceRefresh)
		}
	}
	if entries := logged.AllEntries(); len(entries) != 1 || entries[0].Level != logrus.InfoLevel {
		t.Errorf("logged %v, want one line at info", entries)
	}
}

// A certificate file that is missing when a service starts must not stop it.
func TestAuthorityConnectsWhenItIsAsked(t *testing.T) {
	authority := NewAuthority(GRPCConfig{GRPCAddr: "localhost:1", CACertFile: t.TempDir() + "/missing.pem", Logger: logrus.New()})
	if _, err := authority.ErasedTenants(t.Context()); err == nil {
		t.Error("a call without a readable certificate succeeded")
	}
	if _, err := authority.Confirm(t.Context(), "request", "tenant"); err == nil {
		t.Error("an erasure was confirmed without Commodore")
	}
	if err := authority.Close(); err != nil {
		t.Error(err)
	}
}
