package history

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"yousage/internal/domain"
	"yousage/internal/storage"
)

// ParseCodex returns the single result expected by legacy snapshot fixtures.
func ParseCodex(data []byte, state *CodexState) *domain.Record {
	records := ParseCodexLine(data, state)
	if len(records) == 0 {
		return nil
	}
	return &records[0]
}

// TestCodexLedgerAcrossScans retains compaction, interrupted work and matching quota buckets.
func TestCodexLedgerAcrossScans(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	first := `{"type":"token_usage_record","timestamp":"2026-12-12T00:01:00Z","payload":{"response_id":"a","model":"gpt-6.3-astra","usage":{"input_tokens":100,"output_tokens":10}}}`
	second := `{"type":"token_usage_record","timestamp":"2026-12-12T00:01:02Z","payload":{"response_id":"b","model":"gpt-6.3-astra","usage":{"input_tokens":20,"output_tokens":5}}}`
	snapshot := `{"type":"event_msg","timestamp":"2026-12-12T00:01:03Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":20,"output_tokens":5},"total_token_usage":{"input_tokens":20,"output_tokens":5}},"rate_limits":{"limit_id":"codex"}}}`
	lines := []string{sessionMeta, turnContext, first, `{"type":"compacted","payload":{}}`, turnContext, second}
	writeHistory(t, path, strings.Join(lines, "\n")+"\n")
	read, err := ReadTranscript(t.Context(), path, domain.Codex, domain.Checkpoint{})
	if err != nil || len(read.Records) != 1 || len(read.Tail) != 1 || read.Records[0].Model != "gpt-6.3-astra" || read.Records[0].Totals.Total() != 110 || read.Records[0].DedupeKey == "" {
		t.Fatalf("missing compaction or unfinished request: %v %v %v", read.Records, read.Tail, err)
	}
	lines = append(lines, snapshot, snapshot, strings.Replace(first, `"a"`, `"c"`, 1), `{"type":"turn_aborted","timestamp":"2026-12-12T00:01:04Z","payload":{}}`)
	writeHistory(t, path, strings.Join(lines, "\n")+"\n")
	resumed, err := ReadTranscript(t.Context(), path, domain.Codex, read.Checkpoint)
	if err != nil || !resumed.IsResumed || len(resumed.Records) != 4 || len(resumed.Tail) != 0 {
		t.Fatalf("replay duplicated or dropped usage: %v %v", resumed.Records, err)
	}
	records := resumed.Records
	if records[0].QuotaBucket != "codex" || records[0].Totals.Total() != 25 || !records[1].IsQuotaOnly || !records[2].IsQuotaOnly || records[3].Totals.Total() != 110 || records[0].ContextId == read.Records[0].ContextId {
		t.Fatal(records)
	}
	moved := DedupeMovedCodex([][]domain.Record{records, records})
	if moved[0][0].DedupeKey != records[0].DedupeKey {
		t.Fatal("moving a session replaced its request identity")
	}
}

// TestCodexAnonymousLedger requires an exact reconciliation before charging anonymous gaps.
func TestCodexAnonymousLedger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anonymous.jsonl")
	lines := []string{sessionMeta, turnContext,
		`{"type":"token_usage_record","timestamp":"2026-12-12T00:01:00Z","payload":{"usage":{"input_tokens":15,"output_tokens":2}}}`,
		`{"type":"token_usage_record","timestamp":"2026-12-12T00:02:00Z","payload":{"usage":{"input_tokens":12,"output_tokens":3}}}`,
		`{"type":"event_msg","timestamp":"2026-12-12T00:02:01Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":12,"output_tokens":3},"total_token_usage":{"input_tokens":27,"output_tokens":5}}}}`}
	writeHistory(t, path, strings.Join(lines, "\n")+"\n")
	read, err := ReadTranscript(t.Context(), path, domain.Codex, domain.Checkpoint{})
	if err != nil || len(read.Records) != 2 || read.Records[0].Totals.Total() != 17 || read.Records[1].Totals.Total() != 15 {
		t.Fatal(read.Records, err)
	}
}

// TestCodexRewind rejects stale starts but accepts later requests after a restored context.
func TestCodexRewind(t *testing.T) {
	state := InitialCodexState()
	state.Model = "fixture"
	for _, step := range []struct {
		at, input, total int64
		want             bool
	}{
		{1, 10, 10, true}, {2, 30, 40, true}, {1, 10, 10, false}, {3, 10, 50, true}, {4, 5, 15, true}, {5, 5, 20, true},
	} {
		info := map[string]any{"last_token_usage": map[string]any{"input_tokens": float64(step.input), "output_tokens": 0.0}, "total_token_usage": map[string]any{"input_tokens": float64(step.total), "output_tokens": 0.0}}
		if got := reconcileCodexUsage(info, step.at, &state); (got != nil) != step.want {
			t.Fatalf("step %+v returned %v", step, got)
		}
	}
}

// TestCodexPinnedAccountingFixture checks request reconciliation against hand-calculated usage.
func TestCodexPinnedAccountingFixture(test *testing.T) {
	data, err := os.ReadFile("../../tools/parity/fixtures/codex-usage.json")
	if err != nil {
		test.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name             string            `json:"name"`
			Entries          []json.RawMessage `json:"entries"`
			Expected         []domain.Tokens   `json:"expected"`
			MalformedRecords int               `json:"malformedRecords"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		test.Fatal(err)
	}
	for _, scenario := range fixture.Cases {
		test.Run(scenario.Name, func(test *testing.T) {
			state := InitialCodexState()
			actual := []domain.Tokens{}
			lines := []string{}
			for _, entry := range scenario.Entries {
				compact, _ := json.Marshal(entry)
				lines = append(lines, string(compact))
				if record := ParseCodex(entry, &state); record != nil {
					if err := record.Validate(); err != nil {
						test.Fatal(err)
					}
					actual = append(actual, record.Totals)
				}
			}
			if !reflect.DeepEqual(actual, scenario.Expected) {
				test.Fatalf("usage = %+v, want %+v", actual, scenario.Expected)
			}
			path := filepath.Join(test.TempDir(), "codex.jsonl")
			writeHistory(test, path, strings.Join(lines, "\n")+"\n")
			read, err := ReadTranscript(context.Background(), path, domain.Codex, domain.Checkpoint{})
			if err != nil || len(read.Records) != len(scenario.Expected) {
				test.Fatalf("projected usage lost reconciliation: %+v, %v", read, err)
			}
			var checkpoint struct {
				MalformedRecords int `json:"malformedRecords"`
			}
			if err := json.Unmarshal(read.Checkpoint.Reducer, &checkpoint); err != nil || checkpoint.MalformedRecords != scenario.MalformedRecords {
				test.Fatalf("malformed records = %d, want %d: %v", checkpoint.MalformedRecords, scenario.MalformedRecords, err)
			}
			for index, record := range read.Records {
				if record.Totals != scenario.Expected[index] {
					test.Fatalf("projected record %d = %+v, want %+v", index, record.Totals, scenario.Expected[index])
				}
			}
		})
	}
}

// TestCodexCumulativeCheckpointResume preserves reconciliation and diagnostics across cached scans.
func TestCodexCumulativeCheckpointResume(test *testing.T) {
	ctx := context.Background()
	home := test.TempDir()
	path := filepath.Join(home, "sessions", "codex.jsonl")
	first := `{"type":"event_msg","timestamp":"2026-10-29T12:00:01Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":4},"total_token_usage":{"input_tokens":10,"output_tokens":4}}}}`
	invalid := `{"type":"event_msg","timestamp":"2026-10-29T12:00:02Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":4,"reasoning_output_tokens":5},"total_token_usage":{"input_tokens":20,"output_tokens":8}}}}`
	invalidTail := strings.Replace(invalid, `,"total_token_usage":{"input_tokens":20,"output_tokens":8}`, "", 1)
	next := `{"type":"event_msg","timestamp":"2026-10-29T12:00:03Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":4},"total_token_usage":{"input_tokens":30,"output_tokens":12}}}}`
	data := turnContext + "\n" + first + "\n" + invalid + "\n"
	writeHistory(test, path, data)
	store, err := storage.Open(filepath.Join(test.TempDir(), "state.sqlite"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	collector := Collector{Store: store, HostId: "fixture"}
	sourceId := ""
	for iteration := 0; iteration < 6; iteration++ {
		if iteration == 2 {
			writeHistory(test, path, data+next+"\n")
		}
		if iteration == 3 {
			writeHistory(test, path, data+next+"\n"+invalidTail)
		}
		if iteration == 5 {
			writeHistory(test, path, data+next+"\n"+invalidTail+"\n")
		}
		results, err := collector.Scan(ctx, []Root{{Provider: domain.Codex, Home: home}}, time.Date(2026, 10, 29, 13, 0, 0, 0, time.UTC))
		if err != nil || len(results) != 1 {
			test.Fatal(results, err)
		}
		sourceId = results[0].Fingerprint.Id()
		wantRecords := 1
		if iteration >= 2 {
			wantRecords = 2
		}
		wantMalformed := 1
		if iteration >= 3 {
			wantMalformed = 2
		}
		if len(results[0].Records) != wantRecords || results[0].MalformedRecords != wantMalformed || results[0].MalformedLines != 0 {
			test.Fatalf("scan %d lost cumulative accounting or diagnostics: %+v", iteration, results[0])
		}
	}
	checkpoints, err := store.Checkpoints(ctx, sourceId)
	if err != nil || len(checkpoints) != 1 {
		test.Fatal(checkpoints, err)
	}
	writeHistory(test, path, data+next+"\n"+invalidTail+"\n"+next+"\n")
	read, err := ReadTranscript(ctx, path, domain.Codex, checkpoints[0])
	if err != nil || !read.IsResumed || len(read.Records) != 0 {
		test.Fatal("checkpoint did not suppress cumulative re-emission", read, err)
	}
}
