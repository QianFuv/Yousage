package history

import (
	"context"
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"
	"yousage/internal/domain"
	"yousage/internal/storage"
)

// protoVarint encodes one varint field.
func protoVarint(field int, value uint64) []byte {
	encoded := binary.AppendUvarint(nil, uint64(field)<<3)
	return binary.AppendUvarint(encoded, value)
}

// protoBytes encodes one length-delimited field.
func protoBytes(field int, value []byte) []byte {
	encoded := binary.AppendUvarint(nil, uint64(field)<<3|2)
	encoded = binary.AppendUvarint(encoded, uint64(len(value)))
	return append(encoded, value...)
}

func protoMessage(parts ...[]byte) []byte {
	message := []byte{}
	for _, part := range parts {
		message = append(message, part...)
	}
	return message
}

func protoInstant(instant time.Time) []byte {
	return protoMessage(protoVarint(1, uint64(instant.Unix())), protoVarint(2, uint64(instant.Nanosecond())))
}

// writeAntigravityDatabase creates an agy-shaped conversation database with the given metadata rows.
func writeAntigravityDatabase(test *testing.T, path string, generations, steps [][]byte) {
	test.Helper()
	database, err := sql.Open("sqlite", path)
	if err != nil {
		test.Fatal(err)
	}
	defer database.Close()
	for _, statement := range []string{
		"CREATE TABLE IF NOT EXISTS gen_metadata (idx integer PRIMARY KEY, data blob, size integer NOT NULL DEFAULT 0)",
		"CREATE TABLE IF NOT EXISTS steps (idx integer PRIMARY KEY, step_type integer NOT NULL DEFAULT 0, metadata blob, step_payload blob)",
		"DELETE FROM gen_metadata", "DELETE FROM steps",
	} {
		if _, err := database.Exec(statement); err != nil {
			test.Fatal(err)
		}
	}
	for index, data := range generations {
		if _, err := database.Exec("INSERT INTO gen_metadata (idx, data) VALUES (?, ?)", index, data); err != nil {
			test.Fatal(err)
		}
	}
	for index, data := range steps {
		if _, err := database.Exec("INSERT INTO steps (idx, metadata) VALUES (?, ?)", index, data); err != nil {
			test.Fatal(err)
		}
	}
}

// antigravityFixtureRows returns one request reported by both a generation and a step, an
// unnamed orchestrator request, an empty usage and a corrupt row.
func antigravityFixtureRows(instant time.Time) ([][]byte, [][]byte) {
	generation := protoBytes(1, protoMessage(
		protoVarint(3, 1532),
		protoBytes(4, protoMessage(protoVarint(1, 1532), protoVarint(2, 100), protoVarint(3, 50), protoVarint(5, 1000), protoVarint(9, 20), protoBytes(11, []byte("response-1")))),
		protoBytes(9, protoBytes(4, protoInstant(instant))),
		protoBytes(19, []byte("Gemini 4 Neon")),
	))
	sameRequest := protoMessage(
		protoBytes(9, protoMessage(protoVarint(1, 1532), protoVarint(2, 100), protoVarint(3, 60), protoVarint(5, 900), protoBytes(11, []byte("response-1")))),
		protoBytes(8, protoInstant(instant.Add(time.Second))),
		protoBytes(24, protoVarint(1, 1532)),
	)
	orchestrator := protoMessage(
		protoBytes(9, protoMessage(protoVarint(1, 1537), protoVarint(2, 10), protoVarint(3, 5))),
		protoBytes(8, protoInstant(instant.Add(time.Minute))),
		protoBytes(24, protoVarint(1, 1537)),
	)
	empty := protoMessage(protoBytes(9, protoVarint(1, 1532)), protoBytes(24, protoVarint(1, 1532)))
	corrupt := []byte{0x4a, 0x7f}
	return [][]byte{generation}, [][]byte{sameRequest, orchestrator, empty, corrupt}
}

func TestAntigravityDatabaseMergesRequestsAndNamesModels(test *testing.T) {
	instant := time.Date(2026, 12, 14, 21, 37, 0, 0, time.UTC)
	path := filepath.Join(test.TempDir(), "conversation.db")
	generations, steps := antigravityFixtureRows(instant)
	writeAntigravityDatabase(test, path, generations, steps)
	read, err := ReadTranscript(context.Background(), path, domain.Antigravity, domain.Checkpoint{})
	if err != nil || len(read.Records) != 2 || read.Malformed != 1 || read.IsResumed {
		test.Fatal(read, err)
	}
	merged, orchestrator := read.Records[0], read.Records[1]
	expected := domain.Tokens{UncachedInputTokens: 100, CachedInputTokens: 1000, OutputTokens: 60, ReasoningTokens: 20}
	if merged.Model != "gemini-4-neon" || merged.RateModel != "" || merged.Totals != expected || merged.TimestampMs != instant.UnixMilli() || merged.DedupeKey != "antigravity:11:response-1" || merged.SessionId != "conversation" {
		test.Fatalf("step and generation reports of one request were not merged: %+v", merged)
	}
	if orchestrator.Model != "gemini-pro-orchestrator-neon" || orchestrator.RateModel != "gemini-4-neon" || orchestrator.Totals.Total() != 15 || orchestrator.DedupeKey == "" {
		test.Fatalf("unnamed model was not resolved from its identity: %+v", orchestrator)
	}
	if read.Checkpoint.ParserVersion != ParserVersion || read.Checkpoint.FileSize == 0 || read.Checkpoint.Offset != 0 {
		test.Fatal(read.Checkpoint)
	}
}

func TestAntigravityCollectorReplacesChangedDatabases(test *testing.T) {
	ctx := context.Background()
	directory := filepath.Join(test.TempDir(), "conversations")
	if err := os.MkdirAll(filepath.Join(directory, "nested"), 0700); err != nil {
		test.Fatal(err)
	}
	path := filepath.Join(directory, "nested", "conversation.db")
	now := time.Now()
	generations, steps := antigravityFixtureRows(now.Add(-time.Hour))
	writeAntigravityDatabase(test, path, generations, steps[:1])
	writeHistory(test, filepath.Join(directory, "ignored.jsonl"), `{"type":"session"}`+"\n")
	store, err := storage.Open(filepath.Join(test.TempDir(), "state.sqlite"))
	if err != nil {
		test.Fatal(err)
	}
	defer store.Close()
	collector := Collector{Store: store, HostId: "fixture"}
	for _, expectedRecords := range []int{1, 1, 2} {
		if expectedRecords == 2 {
			writeAntigravityDatabase(test, path, generations, steps)
			later := time.Now().Add(time.Minute)
			if err := os.Chtimes(path, later, later); err != nil {
				test.Fatal(err)
			}
		}
		results, err := collector.Scan(ctx, []Root{{Provider: domain.Antigravity, Home: directory}}, now)
		if err != nil || len(results) != 1 || results[0].Status != "ok" || len(results[0].Records) != expectedRecords || results[0].ScannedFiles != 1 {
			test.Fatal("changed databases must replace, not duplicate, their saved usage", results, err)
		}
	}
}
