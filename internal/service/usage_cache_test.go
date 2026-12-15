package service

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"
	"yousage/internal/accounting"
	"yousage/internal/domain"
	"yousage/internal/refresh"
	"yousage/internal/remote"
)

// TestUsageCachesMatchColdRebuilds covers window changes, future facts and incremental repricing.
func TestUsageCachesMatchColdRebuilds(test *testing.T) {
	service := testService(test)
	ctx := context.Background()
	now := service.Now()
	service.Now = func() time.Time { return now }
	records := []domain.Record{}
	for index, offset := range []time.Duration{-80 * 24 * time.Hour, -25 * 24 * time.Hour, -time.Hour, time.Minute} {
		records = append(records, domain.Record{Provider: domain.Codex, Model: "gpt-5.4", SessionId: "shared", DedupeKey: string(rune('a' + index)), Speed: "fast", TimestampMs: now.Add(offset).UnixMilli(), Totals: domain.Tokens{UncachedInputTokens: 1234567, CachedInputTokens: 12345, OutputTokens: 34}})
	}
	seedReportRecords(test, service, records)
	setRates := func(input, output float64) {
		test.Helper()
		var saved RateSnapshot
		revision, _ := service.Store.ReadSetting(ctx, "public-model-rates", &saved)
		rates := accounting.RateTable{"gpt-5.4": {TokenRates: accounting.TokenRates{Input: input / 1e6, Output: output / 1e6, CacheRead: input / 1e6, CacheCreation: input / 1e6}}}
		if _, err := service.Store.WriteSetting(ctx, "public-model-rates", revision, RateSnapshot{Rates: rates, FetchedAtMs: now.UnixMilli()}); err != nil {
			test.Fatal(err)
		}
	}
	setRates(2.3, 7.9)
	compare := func() {
		test.Helper()
		cold, err := New(ctx, service.Store, nil)
		if err != nil {
			test.Fatal(err)
		}
		defer cold.Close()
		cold.Now = service.Now
		for _, days := range []int{30, 90, 1, 7, 30} {
			window, _ := accounting.BuildWindow(now, days, "UTC")
			got, err := service.localSummary(ctx, window)
			if err != nil {
				test.Fatal(err)
			}
			want, err := cold.localSummary(ctx, window)
			if err != nil {
				test.Fatal(err)
			}
			got.ScanDurationMs, want.ScanDurationMs = 0, 0
			if !reflect.DeepEqual(got, want) {
				test.Fatalf("warm/cold %dd differs: %+v %+v", days, got, want)
			}
		}
	}
	compare()
	now = now.Add(2 * time.Minute)
	compare()
	setRates(3.7, 9.2)
	compare()
	entries, _, _ := service.sourceIndex(ctx)
	checkpoint, err := service.Store.Checkpoint(ctx, entries[0].Source.Fingerprint.Id(), "complete-snapshot")
	if err != nil {
		test.Fatal(err)
	}
	appendRecord := records[0]
	appendRecord.TimestampMs, appendRecord.DedupeKey = now.Add(-time.Minute).UnixMilli(), "appended"
	if _, err := service.Store.CommitFile(ctx, checkpoint, []domain.Record{appendRecord}, false); err != nil {
		test.Fatal(err)
	}
	compare()
	now = now.Add(-3 * time.Minute)
	compare()
}

// TestUsageServesStoredFactsWhileHistoryRefreshIsRunning prevents joining a slow rescan.
func TestUsageServesStoredFactsWhileHistoryRefreshIsRunning(test *testing.T) {
	service := testService(test)
	ctx := context.Background()
	record := domain.Record{Provider: domain.Codex, Model: "stored", SessionId: "saved", Speed: "standard", TimestampMs: service.Now().Add(-time.Hour).UnixMilli(), Totals: domain.Tokens{OutputTokens: 42}}
	seedReportRecords(test, service, []domain.Record{record})
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := service.history.Run(ctx, "local-history", refresh.Request{IsManual: true, IsVisible: true, IsUsagePage: true}, func(owner context.Context) (bool, error) {
			close(entered)
			select {
			case <-release:
				return service.scanHistory(owner)
			case <-owner.Done():
				return false, owner.Err()
			}
		})
		finished <- err
	}()
	<-entered
	defer func() {
		close(release)
		if err := <-finished; err != nil {
			test.Error(err)
		}
	}()
	deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	snapshot, err := service.Usage(deadline, 30, "UTC")
	if err != nil || len(snapshot.Environments) == 0 || len(snapshot.Environments[0].Summary.Buckets) != 1 || snapshot.Environments[0].Summary.Buckets[0].Totals.OutputTokens != 42 {
		test.Fatal("stored facts unavailable during rescan", snapshot, err)
	}
}

// TestCycleCoverageRefreshReusesPricedHistory separates scan coverage from record revisions.
func TestCycleCoverageRefreshReusesPricedHistory(test *testing.T) {
	service := testService(test)
	ctx := context.Background()
	now := service.Now()
	service.Now = func() time.Time { return now }
	duration := 300
	fingerprint := service.fingerprint(domain.Codex, test.TempDir())
	id, err := service.Store.RegisterSource(ctx, fingerprint)
	if err != nil {
		test.Fatal(err)
	}
	reset := now.Add(2 * time.Hour)
	record := domain.Record{Provider: domain.Codex, Model: "fixture", SessionId: "session", Speed: "standard", TimestampMs: now.Add(-time.Hour).UnixMilli(), QuotaBucket: "codex", Totals: domain.Tokens{OutputTokens: 100}, Quota: &domain.QuotaObservation{Windows: []domain.QuotaWindow{{Id: "session", UsedPercent: 20, WindowMinutes: duration, ResetsAt: reset.Unix()}}}}
	checkpoint := domain.Checkpoint{SourceId: id, Path: "session", ModifiedNs: now.UnixNano(), Reducer: json.RawMessage(`{}`)}
	if _, err := service.Store.CommitFile(ctx, checkpoint, []domain.Record{record}, true); err != nil {
		test.Fatal(err)
	}
	if _, err := service.Store.WriteSetting(ctx, "history-index", 0, []sourceIndex{{Source: remote.Source{Fingerprint: fingerprint, Status: "ok"}}}); err != nil {
		test.Fatal(err)
	}
	saved, _ := service.Configuration(ctx)
	saved.Value.Providers = []NativeProvider{{Id: "codex", Driver: "codex", IsEnabled: true}}
	if _, err := service.Store.WriteSetting(ctx, "configuration", saved.Revision, saved.Value); err != nil {
		test.Fatal(err)
	}
	success := now.UnixMilli()
	if err := service.Store.Observe(ctx, domain.Observation{SourceId: id, Status: "ok", SucceededAt: &success}); err != nil {
		test.Fatal(err)
	}
	config, err := service.localConfig(ctx)
	if err != nil {
		test.Fatal(err)
	}
	service.localCycleValues(ctx, config)
	history := service.cycleHistories.histories["codex:"]
	before := reflect.ValueOf(history).FieldByName("records").Pointer()
	now = now.Add(time.Second)
	success = now.UnixMilli()
	if err := service.Store.Observe(ctx, domain.Observation{SourceId: id, Status: "ok", SucceededAt: &success}); err != nil {
		test.Fatal(err)
	}
	service.localCycleValues(ctx, config)
	history = service.cycleHistories.histories["codex:"]
	if before == 0 || reflect.ValueOf(history).FieldByName("records").Pointer() != before || !history.CoveredThrough.Equal(now) {
		test.Fatal("no-change scan rebuilt history or lost new coverage", history.CoveredThrough)
	}
}

// TestLossAndSpeedCachesMatchColdRebuilds keeps memoized reports equal to fresh analyses across
// periods, zones, rolling minutes, repricing, appended facts and clock rollback.
func TestLossAndSpeedCachesMatchColdRebuilds(test *testing.T) {
	service := testService(test)
	ctx := context.Background()
	now := service.Now()
	service.Now = func() time.Time { return now }
	records := []domain.Record{}
	for index, offset := range []time.Duration{-40 * 24 * time.Hour, -20 * 24 * time.Hour, -3 * 24 * time.Hour, -2 * time.Hour, -time.Hour, -10 * time.Minute, time.Minute} {
		records = append(records, domain.Record{Provider: domain.Claude, Model: "claude-fixture", SessionId: "session", DedupeKey: string(rune('a' + index)), Speed: "standard", TimestampMs: now.Add(offset).UnixMilli(), GenerationMs: 4000, Totals: domain.Tokens{UncachedInputTokens: 100, CacheCreationTokens: 50000, OutputTokens: 400}})
	}
	records = append(records, domain.Record{Provider: domain.Claude, Model: "claude-fixture", DedupeKey: "anonymous", Speed: "standard", TimestampMs: now.Add(-time.Hour).UnixMilli(), Totals: domain.Tokens{CacheCreationTokens: 7777, OutputTokens: 1}})
	seedReportRecords(test, service, records)
	setRates := func(input float64) {
		test.Helper()
		var saved RateSnapshot
		revision, _ := service.Store.ReadSetting(ctx, "public-model-rates", &saved)
		rates := accounting.RateTable{"claude-fixture": {TokenRates: accounting.TokenRates{Input: input / 1e6, Output: input / 1e6, CacheRead: input / 1e7, CacheCreation: input / 1e6}}}
		if _, err := service.Store.WriteSetting(ctx, "public-model-rates", revision, RateSnapshot{Rates: rates, FetchedAtMs: now.UnixMilli()}); err != nil {
			test.Fatal(err)
		}
	}
	setRates(3)
	compare := func() {
		test.Helper()
		cold, err := New(ctx, service.Store, nil)
		if err != nil {
			test.Fatal(err)
		}
		defer cold.Close()
		cold.Now = service.Now
		for _, zone := range []string{"UTC", "Asia/Shanghai"} {
			for _, days := range []int{90, 1, 7, 30, 1} {
				gotLoss, err := service.LossReport(ctx, days, zone)
				if err != nil {
					test.Fatal(err)
				}
				wantLoss, err := cold.LossReport(ctx, days, zone)
				if err != nil {
					test.Fatal(err)
				}
				if !reflect.DeepEqual(gotLoss, wantLoss) {
					test.Fatalf("warm/cold loss %dd %s differs: %+v %+v", days, zone, gotLoss, wantLoss)
				}
				gotSpeed, err := service.SpeedReport(ctx, days, zone)
				if err != nil {
					test.Fatal(err)
				}
				wantSpeed, err := cold.SpeedReport(ctx, days, zone)
				if err != nil {
					test.Fatal(err)
				}
				if !reflect.DeepEqual(gotSpeed, wantSpeed) {
					test.Fatalf("warm/cold speed %dd %s differs: %+v %+v", days, zone, gotSpeed, wantSpeed)
				}
				if len(gotLoss.Events) > 0 {
					gotLoss.Events[0].CostUsd = -1
				}
				if len(gotSpeed.Models) > 0 {
					gotSpeed.Models[0].Model = "mutated"
				}
			}
		}
	}
	compare()
	report, err := service.LossReport(ctx, 90, "UTC")
	if err != nil || report.CacheExpiry.Events == 0 || report.CacheWriteTokens == 0 {
		test.Fatal("fixture did not produce loss events and cache writes", report, err)
	}
	for range 20 {
		now = now.Add(time.Minute)
		if _, err := service.SpeedReport(ctx, 1, "UTC"); err != nil {
			test.Fatal(err)
		}
	}
	if _, exists := service.speedCaches[windowSlot(mustWindow(test, now, 90, "UTC"))]; !exists {
		test.Fatal("rolling one-day reports evicted the 90-day report")
	}
	compare()
	setRates(5)
	compare()
	entries, _, _ := service.sourceIndex(ctx)
	checkpoint, err := service.Store.Checkpoint(ctx, entries[0].Source.Fingerprint.Id(), "complete-snapshot")
	if err != nil {
		test.Fatal(err)
	}
	appended := records[0]
	appended.TimestampMs, appended.DedupeKey = now.Add(-time.Minute).UnixMilli(), "appended"
	if _, err := service.Store.CommitFile(ctx, checkpoint, []domain.Record{appended}, false); err != nil {
		test.Fatal(err)
	}
	compare()
	now = now.Add(-3 * time.Minute)
	compare()
	now = now.Add(time.Hour)
	compare()
}

// mustWindow builds a report window for cache slot assertions.
func mustWindow(test *testing.T, now time.Time, days int, zone string) accounting.Window {
	test.Helper()
	window, err := accounting.BuildWindow(now, days, zone)
	if err != nil {
		test.Fatal(err)
	}
	return window
}
