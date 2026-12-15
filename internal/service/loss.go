package service

import (
	"context"
	"slices"
	"sort"
	"time"
	"yousage/internal/accounting"
	"yousage/internal/domain"
)

// CacheDefaultTtl is Anthropic's default cache lifetime and the conservative minimum idle gap for estimates.
const CacheDefaultTtl = 5 * time.Minute

// CacheLongTtl honors explicitly reported one-hour Claude cache writes.
const CacheLongTtl = time.Hour

// CacheRewriteMinimumTokens excludes small incremental context additions (strictly more than 20,000).
const CacheRewriteMinimumTokens int64 = 20000

// CacheRewriteContextFraction requires a rewrite to cover at least 80% of the preceding cached context.
const CacheRewriteContextFraction = 0.8

// CachePreviousReadFraction requires at least half of the previous OpenAI input to have been cached.
const CachePreviousReadFraction = 0.5

// CacheCollapsedReadFraction defines a cache collapse as no more than 20% cached input.
const CacheCollapsedReadFraction = 0.2

// LossEventLimit caps the newest detail rows without limiting report totals.
const LossEventLimit = 200

// LossReport summarizes local cache-expiry rewrites.
type LossReport struct {
	Window           accounting.Window `json:"window"`
	CacheExpiry      LossTotals        `json:"cacheExpiry"`
	Providers        []LossProvider    `json:"providers"`
	Days             []LossDay         `json:"days"`
	Events           []LossEvent       `json:"events"`
	CacheWriteTokens int64             `json:"cacheWriteTokens"`
}

// LossTotals counts events including zero-cost and unpriced observations.
type LossTotals struct {
	Events  int     `json:"events"`
	Tokens  int64   `json:"tokens"`
	CostUsd float64 `json:"costUsd"`
}

// LossProvider totals one provider's cache-expiry rewrites, like the provider rows of Usage.
type LossProvider struct {
	Provider string  `json:"provider"`
	Events   int     `json:"events"`
	Tokens   int64   `json:"tokens"`
	CostUsd  float64 `json:"costUsd"`
}

// LossDay includes every daily or hourly bucket, even when no loss was observed.
type LossDay struct {
	Day              string            `json:"day"`
	CacheExpiryUsd   float64           `json:"cacheExpiryUsd"`
	CacheExpiryCount int               `json:"cacheExpiryCount"`
	Providers        []LossProviderDay `json:"providers"`
}

// LossProviderDay is one provider's share of a bucket; providers without loss in it are omitted.
type LossProviderDay struct {
	Provider string  `json:"provider"`
	CostUsd  float64 `json:"costUsd"`
	Count    int     `json:"count"`
}

// LossEvent contains only request metadata and derived costs, never diagnostic or transcript text.
type LossEvent struct {
	Kind      string  `json:"kind"`
	Provider  string  `json:"provider"`
	Model     string  `json:"model"`
	SessionId string  `json:"sessionId"`
	AtMs      int64   `json:"atMs"`
	IdleMs    int64   `json:"idleMs"`
	Tokens    int64   `json:"tokens"`
	CostUsd   float64 `json:"costUsd"`
	Precision string  `json:"precision"`
}

// LossReport reads the same local retained and deduplicated usage facts as Usage.
func (service *Service) LossReport(ctx context.Context, days int, timeZone string) (LossReport, error) {
	now := service.Now()
	window, err := accounting.BuildWindow(now, days, timeZone)
	if err != nil {
		return LossReport{}, err
	}
	entries, _, err := service.sourceIndex(ctx)
	if err != nil {
		return LossReport{}, err
	}
	horizon, err := service.lossHorizon(ctx, entries, now)
	if err != nil {
		return LossReport{}, err
	}
	return projectLoss(horizon, window, now), nil
}

// lossHorizonCache keeps the window-independent loss analysis of unchanged history.
type lossHorizonCache struct {
	key   [32]byte
	value lossHorizon
	reportValidity
}

// lossHorizon reuses one analysis of all retained facts for every period, zone and rolling minute.
// Misses are serialized so concurrent readers do not build the same large analysis twice.
func (service *Service) lossHorizon(ctx context.Context, entries []sourceIndex, now time.Time) (lossHorizon, error) {
	service.lossMutex.Lock()
	defer service.lossMutex.Unlock()
	rates := service.Rates(ctx)
	key, ids, err := service.historyCacheKey(ctx, entries, now, "loss", rates.encodedRates)
	if err != nil {
		return lossHorizon{}, err
	}
	if cached := service.lossCache; cached.key == key && cached.isValid(now) {
		return cached.value, nil
	}
	// Retained context before any window is needed to classify its first request.
	_, bySource, err := service.localHistoryRecords(ctx, entries, now.Add(-90*24*time.Hour), now, false)
	if err != nil {
		return lossHorizon{}, err
	}
	horizon := buildLossHorizon(bySource, accounting.AggregateOptions{Rates: rates.Rates}, now)
	service.lossCache = lossHorizonCache{key: key, value: horizon, reportValidity: reportValidity{since: now, until: service.Store.CachedHistoryValidUntil(ids, now)}}
	return horizon, nil
}

// cacheRewrite recognizes context reuse that collapsed, independently of its cause.
func cacheRewrite(previous, current domain.Record) (int64, string, bool) {
	if current.Provider == domain.Pi && (previous.CacheTtlMs == 0 || current.CacheTtlMs == 0) {
		return 0, "exact", false
	}
	if previous.Model != current.Model {
		return 0, "exact", false
	}
	before, after := previous.Totals, current.Totals
	previousContext := before.CachedInputTokens + before.CacheCreationTokens
	if current.Provider == domain.Claude || after.CacheCreationTokens > 0 {
		written := after.CacheCreationTokens
		if written <= CacheRewriteMinimumTokens || written <= after.CachedInputTokens || previousContext <= CacheRewriteMinimumTokens || float64(written) < float64(previousContext)*CacheRewriteContextFraction {
			return 0, "exact", false
		}
		return min(written, previousContext), "exact", true
	}
	if current.Provider != domain.Codex {
		return 0, "estimated", false
	}
	beforeInput := before.UncachedInputTokens + before.CachedInputTokens
	afterInput := after.UncachedInputTokens + after.CachedInputTokens
	resent := min(after.UncachedInputTokens, max(0, before.CachedInputTokens-after.CachedInputTokens))
	if resent <= CacheRewriteMinimumTokens || float64(before.CachedInputTokens) < float64(beforeInput)*CachePreviousReadFraction || float64(after.CachedInputTokens) > float64(afterInput)*CacheCollapsedReadFraction || float64(afterInput) < float64(beforeInput)*CacheRewriteContextFraction {
		return 0, "estimated", false
	}
	return resent, "estimated", true
}

func cacheTtl(previous domain.Record) int64 {
	if previous.CacheTtlMs == CacheLongTtl.Milliseconds() {
		return CacheLongTtl.Milliseconds()
	}
	return CacheDefaultTtl.Milliseconds()
}

// lossWrite is one cache write that a window counts when its request falls inside the window.
type lossWrite struct {
	atMs, tokens int64
}

// lossHorizon holds the window-independent loss facts of all eligible records.
// Events and writes are shared by cached reports and must not be modified.
type lossHorizon struct {
	events []LossEvent
	writes []lossWrite
}

// analyzeLoss compares requests only within one native transcript context and assigns losses to window buckets.
func analyzeLoss(records []domain.Record, options accounting.AggregateOptions, now time.Time) LossReport {
	return projectLoss(buildLossHorizon([][]domain.Record{records}, options, now), options.Window, now)
}

// lossRecord locates one record in the grouped input without copying it.
type lossRecord struct {
	group, index int
}

// buildLossHorizon finds every cache-expiry rewrite without a window, because predecessors and
// inherited cache lifetimes do not depend on which requests a window later shows.
// Groups are read in order and never modified; sessions hold positions instead of record copies.
func buildLossHorizon(groups [][]domain.Record, options accounting.AggregateOptions, now time.Time) lossHorizon {
	horizon := lossHorizon{}
	pricer := accounting.NewPricer(options.Rates, options.Overrides)
	sessions := map[string][]lossRecord{}
	for group, records := range groups {
		for index := range records {
			record := &records[index]
			if record.IsQuotaOnly || record.TimestampMs > now.UnixMilli() || record.ErrorKind != "" {
				continue
			}
			if record.Totals.CacheCreationTokens != 0 {
				horizon.writes = append(horizon.writes, lossWrite{atMs: record.TimestampMs, tokens: record.Totals.CacheCreationTokens})
			}
			// Unknown session identities cannot safely share predecessors.
			if record.SessionId == "" {
				continue
			}
			key := string(record.Provider) + "\x00" + record.SessionId + "\x00" + record.ContextId
			if record.Provider == domain.Pi {
				key = record.SourcePath + "\x00" + key
			}
			sessions[key] = append(sessions[key], lossRecord{group: group, index: index})
		}
	}
	resolve := func(position lossRecord) domain.Record {
		record := groups[position.group][position.index]
		if model, exists := options.Aliases[record.Model]; exists {
			record.Model, record.RateModel = model, ""
		}
		return record
	}
	for _, session := range sessions {
		sort.SliceStable(session, func(first, second int) bool {
			return groups[session[first].group][session[first].index].TimestampMs < groups[session[second].group][session[second].index].TimestampMs
		})
		var previous domain.Record
		hasPrevious := false
		for _, position := range session {
			record := resolve(position)
			if hasPrevious {
				idle := record.TimestampMs - previous.TimestampMs
				if tokens, precision, isRewrite := cacheRewrite(previous, record); isRewrite && idle > cacheTtl(previous) {
					cost := pricer.CacheRewriteCost(record, tokens, record.Totals.CacheCreationTokens > 0)
					horizon.events = append(horizon.events, LossEvent{Kind: "cacheExpiry", Provider: string(record.Provider), Model: record.Model, SessionId: record.SessionId, AtMs: record.TimestampMs, IdleMs: idle, Tokens: tokens, CostUsd: cost, Precision: precision})
				}
			}
			current := record
			if hasPrevious && current.Model == previous.Model && current.CacheTtlMs == 0 && current.Totals.CachedInputTokens > 0 {
				current.CacheTtlMs = previous.CacheTtlMs
			}
			previous = current
			hasPrevious = true
		}
	}
	return horizon
}

// projectLoss totals the horizon's writes and rewrites inside one window and caps the detail rows.
func projectLoss(horizon lossHorizon, window accounting.Window, now time.Time) LossReport {
	result := LossReport{Window: window, Providers: []LossProvider{}, Days: []LossDay{}, Events: []LossEvent{}}
	location := accounting.Location(window.TimeZone)
	dayPositions := map[string]int{}
	for _, label := range window.BucketLabels() {
		dayPositions[label] = len(result.Days)
		result.Days = append(result.Days, LossDay{Day: label, Providers: []LossProviderDay{}})
	}
	for _, write := range horizon.writes {
		if _, isIncluded := reportBucket(window, location, write.atMs, now); isIncluded {
			result.CacheWriteTokens += write.tokens
		}
	}
	for _, event := range horizon.events {
		if _, isIncluded := reportBucket(window, location, event.AtMs, now); isIncluded {
			result.Events = append(result.Events, event)
		}
	}
	providers := map[string]*LossProvider{}
	for _, event := range result.Events {
		day, _ := reportBucket(window, location, event.AtMs, now)
		daily := &result.Days[dayPositions[day]]
		daily.CacheExpiryUsd += event.CostUsd
		daily.CacheExpiryCount++
		result.CacheExpiry.Events++
		result.CacheExpiry.Tokens += event.Tokens
		result.CacheExpiry.CostUsd += event.CostUsd
		provider := providers[event.Provider]
		if provider == nil {
			provider = &LossProvider{Provider: event.Provider}
			providers[event.Provider] = provider
		}
		provider.Events++
		provider.Tokens += event.Tokens
		provider.CostUsd += event.CostUsd
		position := sort.Search(len(daily.Providers), func(index int) bool { return daily.Providers[index].Provider >= event.Provider })
		if position == len(daily.Providers) || daily.Providers[position].Provider != event.Provider {
			daily.Providers = slices.Insert(daily.Providers, position, LossProviderDay{Provider: event.Provider})
		}
		daily.Providers[position].CostUsd += event.CostUsd
		daily.Providers[position].Count++
	}
	for _, provider := range providers {
		result.Providers = append(result.Providers, *provider)
	}
	sort.Slice(result.Providers, func(first, second int) bool {
		left, right := result.Providers[first], result.Providers[second]
		if left.CostUsd != right.CostUsd {
			return left.CostUsd > right.CostUsd
		}
		return left.Provider < right.Provider
	})
	sort.Slice(result.Events, func(first, second int) bool {
		left, right := result.Events[first], result.Events[second]
		if left.AtMs != right.AtMs {
			return left.AtMs > right.AtMs
		}
		if left.Provider != right.Provider {
			return left.Provider < right.Provider
		}
		if left.SessionId != right.SessionId {
			return left.SessionId < right.SessionId
		}
		if left.Model != right.Model {
			return left.Model < right.Model
		}
		if left.IdleMs != right.IdleMs {
			return left.IdleMs > right.IdleMs
		}
		return left.Tokens > right.Tokens
	})
	if len(result.Events) > LossEventLimit {
		result.Events = result.Events[:LossEventLimit]
	}
	return result
}
