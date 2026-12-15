package quota

import (
	"os"
	"testing"
	"yousage/internal/managedprocess"
)

func TestAntigravityUsageKeepsOnlyGeminiWindows(t *testing.T) {
	report := []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
		{"name":"Gemini Models","buckets":[
			{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.9879,"reset_time":"2026-12-21T21:37:29Z"},
			{"id":"gemini-5h","window":"5h","remaining_fraction":0.25,"reset_time":"2026-12-15T02:37:29Z"}]},
		{"name":"Claude and GPT models","buckets":[
			{"id":"3p-weekly","window":"weekly","remaining_fraction":1},
			{"id":"3p-5h","window":"5h","remaining_fraction":-0.5},
			{"id":"3p-missing","window":"5h"}]}]}}}`)
	limits, err := MapAntigravity(report, "checked")
	if err != nil || len(limits.Windows) != 2 {
		t.Fatal(limits, err)
	}
	session, weekly := limits.Windows[0], limits.Windows[1]
	if session.Id != "gemini-5h" || session.Kind != "session" || session.Label != "Session" || session.UsedPercent != 75 || session.ResetsAt != "2026-12-15T02:37:29.000Z" || *session.WindowDurationMins != 300 {
		t.Fatal(session)
	}
	if weekly.Id != "gemini-weekly" || weekly.Kind != "weekly" || weekly.Label != "Weekly" || *weekly.WindowDurationMins != 7*24*60 {
		t.Fatal(weekly)
	}
}

func TestAntigravityUsageRejectsFailedOrEmptyReports(t *testing.T) {
	for _, report := range []string{
		`{"status":"ERROR","command":{"name":"usage","data":{"groups":[]}}}`,
		`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[]}]}}}`,
		`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Claude and GPT models","buckets":[{"id":"3p-5h","window":"5h","remaining_fraction":0.5}]}]}}}`,
		`not json`,
	} {
		if limits, err := MapAntigravity([]byte(report), "checked"); err == nil {
			t.Fatal(report, limits)
		}
	}
}

func TestAntigravityProbeWithoutExecutableIsUnsupported(t *testing.T) {
	account := ProbeAntigravity(t.Context(), managedprocess.Options{}, true)
	if account.Limits.Unavailable == nil || account.Limits.Unavailable.Reason != "unsupported" {
		t.Fatal(account.Limits)
	}
}

func TestAntigravityProbeDisablesSelfUpdate(t *testing.T) {
	t.Setenv("AGY_CLI_DISABLE_AUTO_UPDATE", "1")
	for _, environment := range [][]string{nil, append(os.Environ(), "agy_cli_disable_auto_update=1")} {
		account := ProbeAntigravity(t.Context(), managedprocess.Options{Executable: codexExecutable, Environment: environment}, true)
		if account.Limits.Unavailable != nil || len(account.Limits.Windows) != 1 {
			t.Fatal(environment == nil, account.Limits)
		}
	}
}
