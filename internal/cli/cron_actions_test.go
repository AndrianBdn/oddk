package cli_test

import (
	"net/http"
	"strings"
	"testing"
)

func TestCronLogsVerificationFailure(t *testing.T) {
	f := &fakeDaemon{handle: func(w http.ResponseWriter, _ *http.Request) bool {
		_, _ = w.Write([]byte(`{"logs":[
			{"instanceName":"old-log","backupStatus":"ok"},
			{"instanceName":"*snapshot*","backupStatus":"ok","verifyStatus":"fail","verifyError":"snapshot 7 damaged"}
		]}`))
		return true
	}}
	env := f.start(t)
	for _, format := range []string{"table", "json"} {
		args := []string{"cron", "logs", "--failures"}
		label := "VERIFY"
		if format == "json" {
			args = append(args, "--json")
			label = `"verifyStatus": "fail"`
		}
		out, err := runCLI(t, env, args...)
		if err != nil || !strings.Contains(out, label) || !strings.Contains(out, "snapshot 7 damaged") || strings.Contains(out, "old-log") {
			t.Fatalf("%s: %q, %v", format, out, err)
		}
	}
}
