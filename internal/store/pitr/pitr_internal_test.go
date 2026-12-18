package pitr

import (
	"strings"
	"testing"
	"time"
)

func TestShippingStalls(t *testing.T) {
	now := time.Now()
	st := Status{ArchiveIntervalSeconds: 60, BaseID: 1, Started: now.Add(-time.Hour), Through: now.Add(-time.Minute)}
	if got := st.problem(now); got != "" {
		t.Fatalf("healthy stream: %s", got)
	}
	st.Offsite = true
	if got := st.problem(now); !strings.Contains(got, "offsite") {
		t.Fatalf("missed upload lag: %s", got)
	}
	st.UploadedThrough = st.Through
	if got := st.problem(now); got != "" {
		t.Fatalf("caught up: %s", got)
	}
	if got := st.problem(now.Add(3 * time.Minute)); !strings.Contains(got, "behind") {
		t.Fatalf("missed stalled capture: %s", got)
	}
	st.Failure = "missing WAL segment"
	if got := st.problem(now); got != st.Failure {
		t.Fatalf("hid failure: %s", got)
	}
}

func TestArchiveInterval(t *testing.T) {
	for _, value := range []string{"", "0", "-1m", "59s", "60.5s", "1h1s", "5"} {
		if _, err := ParseArchiveInterval(value); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	for _, value := range []string{"60s", "90s", "5m", "1h"} {
		if _, err := ParseArchiveInterval(value); err != nil {
			t.Errorf("%s: %v", value, err)
		}
	}
	now := time.Now()
	st := Status{ArchiveIntervalSeconds: 300, BaseID: 1, Started: now.Add(-time.Hour), Through: now.Add(-6 * time.Minute), Offsite: true, UploadedThrough: now.Add(-6 * time.Minute)}
	if got := st.problem(now); got != "" {
		t.Fatalf("early alert %q", got)
	}
	if got := st.problem(now.Add(2 * time.Minute)); !strings.Contains(got, "behind") {
		t.Fatalf("missed alert %q", got)
	}
}

func TestFirstHeartbeatIndependentOfInterval(t *testing.T) {
	now := time.Now()
	st := Status{BaseID: 1, Started: now.Add(-4 * time.Minute), ArchiveIntervalSeconds: 3600}
	if !strings.Contains(st.problem(now), "no WAL heartbeat") {
		t.Fatal("initial heartbeat alert deferred by long interval")
	}
}
