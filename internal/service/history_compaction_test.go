package service

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"testing"
	"time"
	"yousage/internal/domain"
	"yousage/internal/history"
	"yousage/internal/remote"
)

// TestHistoryReadsMatchPerFileCopies checks that compacting each source in place keeps the facts,
// order, moved-file and global deduplication, and source paths of copying every file separately.
func TestHistoryReadsMatchPerFileCopies(test *testing.T) {
	service := testService(test)
	ctx := context.Background()
	now := service.Now()
	service.Now = func() time.Time { return now }
	at := func(offset time.Duration) int64 { return now.Add(offset).UnixMilli() }
	usage := func(provider domain.Provider, session, key string, offset time.Duration, output int64) domain.Record {
		return domain.Record{Provider: provider, Model: "fixture", SessionId: session, DedupeKey: key, Speed: "standard", QuotaBucket: "codex", TimestampMs: at(offset), Totals: domain.Tokens{OutputTokens: output}}
	}
	quotaOnly := usage(domain.Codex, "moved", "", -2*time.Hour, 0)
	quotaOnly.IsQuotaOnly, quotaOnly.Totals = true, domain.Tokens{}
	quotaOnly.Quota = &domain.QuotaObservation{Windows: []domain.QuotaWindow{{Id: "primary", UsedPercent: 30, WindowMinutes: 300, ResetsAt: now.Add(time.Hour).Unix()}}}
	failed := usage(domain.Codex, "solo", "", -50*time.Minute, 5)
	failed.ErrorKind, failed.Totals, failed.Speed = "streamDisconnected", domain.Tokens{}, ""
	files := map[domain.Provider]map[string][]domain.Record{
		domain.Codex: {
			"a-original": {usage(domain.Codex, "moved", "", -3*time.Hour, 1), quotaOnly, usage(domain.Codex, "moved", "", -2*time.Hour, 2), usage(domain.Codex, "shared-key", "global", -90*time.Minute, 3)},
			"b-moved":    {usage(domain.Codex, "moved", "", -3*time.Hour, 1), usage(domain.Codex, "moved", "", -2*time.Hour, 2), usage(domain.Codex, "moved", "", -time.Hour, 4)},
			"c-other":    {failed, usage(domain.Codex, "solo", "", -40*time.Minute, 6), usage(domain.Codex, "solo", "", time.Hour, 7), usage(domain.Codex, "solo", "", -30*time.Minute, 8)},
		},
		domain.Claude: {
			"a-claude": {usage(domain.Claude, "c1", "global", -80*time.Minute, 9), usage(domain.Claude, "c1", "unique", -70*time.Minute, 10)},
			"b-claude": {usage(domain.Claude, "c2", "", -60*time.Minute, 11)},
		},
	}
	entries := []sourceIndex{}
	for _, provider := range []domain.Provider{domain.Codex, domain.Claude} {
		fingerprint := service.fingerprint(provider, test.TempDir())
		id, err := service.Store.RegisterSource(ctx, fingerprint)
		if err != nil {
			test.Fatal(err)
		}
		for path, records := range files[provider] {
			checkpoint := domain.Checkpoint{SourceId: id, Path: path, ModifiedNs: now.UnixNano(), Reducer: json.RawMessage(`{}`)}
			if _, err := service.Store.CommitFile(ctx, checkpoint, records, true); err != nil {
				test.Fatal(err)
			}
		}
		entries = append(entries, sourceIndex{Source: remote.Source{Fingerprint: fingerprint, Status: "ok"}})
	}
	for _, shouldIncludeQuota := range []bool{false, true} {
		_, got, err := service.localHistoryRecordsBetween(ctx, entries, now.Add(-24*time.Hour), now.Add(-24*time.Hour), now, shouldIncludeQuota)
		if err != nil {
			test.Fatal(err)
		}
		want := perFileHistoryRecords(test, service, entries, now, shouldIncludeQuota)
		if !reflect.DeepEqual(got, want) {
			test.Fatalf("quota=%v compacted reads differ:\n got %+v\nwant %+v", shouldIncludeQuota, got, want)
		}
	}
}

// perFileHistoryRecords is the reference read: one fresh slice per file, then fresh per-source copies.
func perFileHistoryRecords(test *testing.T, service *Service, entries []sourceIndex, now time.Time, shouldIncludeQuota bool) [][]domain.Record {
	test.Helper()
	ctx := context.Background()
	cutoff := now.Add(-24 * time.Hour)
	files, owners := [][]domain.Record{}, []int{}
	for position, entry := range entries {
		id := entry.Source.Fingerprint.Id()
		var byPath map[string][]domain.Record
		var err error
		switch {
		case entry.Source.Fingerprint.Provider == domain.Codex && shouldIncludeQuota:
			byPath, err = service.Store.FileCodexRecordsBetween(ctx, id, cutoff.UnixNano(), cutoff.UnixMilli(), now.UnixMilli(), true)
		case entry.Source.Fingerprint.Provider == domain.Codex:
			byPath, err = service.Store.FileCodexUsageRecordsBetween(ctx, id, cutoff.UnixNano(), cutoff.UnixMilli(), now.UnixMilli())
		case shouldIncludeQuota:
			byPath, err = service.Store.FileRecordsSince(ctx, id, cutoff.UnixNano())
		default:
			byPath, err = service.Store.FileUsageRecordsSince(ctx, id, cutoff.UnixNano())
		}
		if err != nil {
			test.Fatal(err)
		}
		paths := []string{}
		for path := range byPath {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		for _, path := range paths {
			files, owners = append(files, byPath[path]), append(owners, position)
		}
	}
	bySource := make([][]domain.Record, len(entries))
	seen := map[string]bool{}
	for index, records := range history.DedupeMovedCodex(files) {
		for _, record := range records {
			if record.TimestampMs > now.UnixMilli() || !shouldIncludeQuota && (record.IsQuotaOnly || record.ErrorKind != "") {
				continue
			}
			if record.DedupeKey != "" {
				if seen[record.DedupeKey] {
					continue
				}
				seen[record.DedupeKey] = true
			}
			record.SourcePath = entries[owners[index]].Source.Fingerprint.ResolvedHomePath
			bySource[owners[index]] = append(bySource[owners[index]], record)
		}
	}
	return bySource
}
