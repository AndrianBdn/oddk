package cli_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestRestoreTargetFailsClosed(t *testing.T) {
	f := &fakeDaemon{}
	env := f.start(t)
	for _, bad := range []string{"", "2025-03-01", "2025-03-01T00:00:00.123456789Z"} {
		if _, err := runCLI(t, env, "snapshot", "restore-instance", "--instance", "app", "--id", "7", "--yes", "--to", bad); err == nil {
			t.Errorf("accepted --to %q", bad)
		}
	}
	if calls := f.recorded(); len(calls) != 0 {
		t.Fatalf("sent invalid target: %v", calls)
	}
	// Older daemons ignore unknown request fields. A separate route makes
	// a mixed-version CLI fail before it can destroy a cluster.
	if _, err := runCLI(t, env, "snapshot", "restore-instance", "--instance", "app", "--id", "7", "--yes", "--to", "2025-03-01T00:00:00Z"); err == nil {
		t.Fatal("expected old daemon refusal")
	}
	if calls := f.recorded(); len(calls) != 1 || calls[0] != "POST /api/snapshot/restore-instance-to" {
		t.Fatalf("unsafe fallback: %v", calls)
	}
}

func TestPITRCLI(t *testing.T) {
	f := &fakeDaemon{handle: func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/rdbms/app/pitr":
			_, _ = w.Write([]byte(`{"enabled":true,"status":{"baseId":42,"baseFrom":"2025-08-01T09:35:00.111111Z","through":"2025-08-01T10:00:00.999999Z","lagSeconds":20}}`))
		case "/api/snapshot/restore-instance-to":
			var body struct {
				To string `json:"to"`
				ID int    `json:"snapshotId"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.To != "2025-08-01T09:50:00Z" || body.ID != 42 {
				t.Errorf("bad PITR request: %+v %v", body, err)
			}
			_, _ = w.Write([]byte(`{"instance":"app","recoveredTo":"2025-08-01T09:50:00Z"}`))
		default:
			return false
		}
		return true
	}}
	env := f.start(t)
	out, err := runCLI(t, env, "pitr", "status", "app")
	if err != nil || !strings.Contains(out, ".111111Z") || !strings.Contains(out, ".999999Z") {
		t.Fatalf("imprecise status %q %v", out, err)
	}
	out, err = runCLI(t, env, "snapshot", "restore-instance", "--instance", "app", "--id", "42", "--to", "2025-08-01T09:50:00Z", "--yes", "--json")
	if err != nil || !json.Valid([]byte(out)) {
		t.Fatalf("restore output %q %v", out, err)
	}
}

func TestPITRBaseFailureKeepsData(t *testing.T) {
	out, err := snapshotMake(t, `{"instances":[{"name":"app","hasData":true}],"captureFailures":[{"instance":"app","dataCaptured":true,"error":"timeline changed"}]}`)
	if err == nil || !strings.Contains(out, "PITR unavailable") || strings.Contains(out, "NO database contents") {
		t.Fatalf("misleading PITR capture failure %q %v", out, err)
	}
}

func TestPITRIntervalAndAutomaticSource(t *testing.T) {
	f := &fakeDaemon{handle: func(w http.ResponseWriter, r *http.Request) bool {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		switch r.URL.Path {
		case "/api/rdbms/app/pitr/enable-with-interval":
			if body["archiveInterval"] != "5m" {
				t.Errorf("bad interval %v", body)
			}
			_, _ = w.Write([]byte(`{"status":{"archiveIntervalSeconds":300,"baseId":9}}`))
		case "/api/snapshot/restore-instance-to":
			if len(body) != 2 || body["instance"] != "app" || body["to"] != "2025-03-01T00:00:00Z" {
				t.Errorf("unexpected source %v", body)
			}
			_, _ = w.Write([]byte(`{"instance":"app","snapshotId":9,"recoveredTo":"2025-03-01T00:00:00Z"}`))
		default:
			return false
		}
		return true
	}}
	env := f.start(t)
	for _, args := range [][]string{
		{"pitr", "enable", "app", "--archive-interval", "59s"},
		{"pitr", "enable", "app", "--archive-interval", "2h"},
		{"snapshot", "restore-instance", "--instance", "app", "--yes"},
		{"snapshot", "restore-instance", "--instance", "app", "--yes", "--to", "2025-03-01T00:00:00Z", "--id", "0"},
		{"snapshot", "restore-instance", "--instance", "app", "--yes", "--to", "2025-03-01T00:00:00Z", "--endpoint", "unexpected"},
	} {
		if _, err := runCLI(t, env, args...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if len(f.recorded()) != 0 {
		t.Fatal("sent invalid command")
	}
	if out, err := runCLI(t, env, "pitr", "enable", "app", "--archive-interval", "5m"); err != nil || !strings.Contains(out, "5m") || strings.Contains(out, "snapshot make") {
		t.Fatalf("update %q %v", out, err)
	}
	if out, err := runCLI(t, env, "snapshot", "restore-instance", "--instance", "app", "--yes", "--to", "2025-03-01T00:00:00Z"); err != nil || !strings.Contains(out, "base snapshot #9") {
		t.Fatalf("automatic restore %q %v", out, err)
	}
}
