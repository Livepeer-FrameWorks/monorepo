package logging

import "testing"

func TestNewLoggerWithService(t *testing.T) {
	l := NewLoggerWithService("svc-a")
	entry := l.WithField("k", "v")
	if entry == nil {
		t.Fatalf("expected non-nil entry")
	}
}

// Go's test cache records every os.Getenv call in order, so a LOG_LEVEL read
// per logger makes the cache key depend on how many loggers a run built.
func TestNewLoggerReadsLogLevelOncePerProcess(t *testing.T) {
	first := NewLogger().GetLevel()
	other := "error"
	if first == ErrorLevel {
		other = "debug"
	}
	t.Setenv("LOG_LEVEL", other)
	if got := NewLogger().GetLevel(); got != first {
		t.Fatalf("NewLogger level = %s after LOG_LEVEL changed, want the first read %s", got, first)
	}
}
