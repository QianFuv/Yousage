package history

import (
	"encoding/json"
	"math"
	"yousage/internal/domain"
)

const maxCodexTokenCount = 1<<53 - 1

type codexTokenUsage struct {
	Input     int64 `json:"input_tokens"`
	Cached    int64 `json:"cached_input_tokens"`
	Creation  int64 `json:"cache_write_input_tokens"`
	Output    int64 `json:"output_tokens"`
	Reasoning int64 `json:"reasoning_output_tokens"`
	Total     int64 `json:"total_tokens"`
}

// readCodexTokenUsage defaults omitted counters and validates their inclusive categories.
func readCodexTokenUsage(value any) *codexTokenUsage {
	raw := object(value)
	input, hasInput := raw["input_tokens"].(float64)
	output, hasOutput := raw["output_tokens"].(float64)
	if !hasInput || !hasOutput {
		return nil
	}
	values := [6]int64{}
	for index, key := range []string{"input_tokens", "cached_input_tokens", "cache_write_input_tokens", "output_tokens", "reasoning_output_tokens", "total_tokens"} {
		value, exists := raw[key]
		if !exists {
			value = float64(0)
			if key == "total_tokens" {
				value = input + output
			}
		}
		number, ok := value.(float64)
		if !ok || !domain.Finite(number) || number < 0 || number > maxCodexTokenCount || math.Trunc(number) != number {
			return nil
		}
		values[index] = int64(number)
	}
	usage := codexTokenUsage{values[0], values[1], values[2], values[3], values[4], values[5]}
	if usage.Cached > usage.Input || usage.Creation > usage.Input-usage.Cached || usage.Reasoning > usage.Output || usage.Total < usage.Input || usage.Output > usage.Total-usage.Input {
		return nil
	}
	return &usage
}

// combineCodexUsage validates a cumulative sum or unseen prefix using the same counter invariants.
func combineCodexUsage(previous, last *codexTokenUsage, direction float64) *codexTokenUsage {
	if previous == nil {
		previous = &codexTokenUsage{}
	}
	return readCodexTokenUsage(map[string]any{
		"input_tokens":             float64(previous.Input) + direction*float64(last.Input),
		"cached_input_tokens":      float64(previous.Cached) + direction*float64(last.Cached),
		"cache_write_input_tokens": float64(previous.Creation) + direction*float64(last.Creation),
		"output_tokens":            float64(previous.Output) + direction*float64(last.Output),
		"reasoning_output_tokens":  float64(previous.Reasoning) + direction*float64(last.Reasoning),
		"total_tokens":             float64(previous.Total) + direction*float64(last.Total),
	})
}

func (usage codexTokenUsage) tokens() domain.Tokens {
	return domain.Tokens{UncachedInputTokens: usage.Input - usage.Cached - usage.Creation, CachedInputTokens: usage.Cached, CacheCreationTokens: usage.Creation, OutputTokens: usage.Output, ReasoningTokens: usage.Reasoning}
}

func requestUsage(record domain.Record) *codexTokenUsage {
	tokens := record.Totals
	return &codexTokenUsage{Input: tokens.Total() - tokens.OutputTokens, Cached: tokens.CachedInputTokens, Creation: tokens.CacheCreationTokens, Output: tokens.OutputTokens, Reasoning: tokens.ReasoningTokens, Total: tokens.Total()}
}

func isForkCopy(state *CodexState, instant int64) bool {
	if !state.SuppressingForkCopies {
		return false
	}
	if instant-state.ForkCopyAnchorMs < 1000 {
		clearCodexTiming(state)
		state.ForkCopyAnchorMs = instant
		return true
	}
	state.SuppressingForkCopies = false
	state.LastUsageSignature = ""
	return false
}

// readCodexRequest keeps the most recent identified request replayable until its quota snapshot arrives.
func readCodexRequest(record, payload map[string]any, state *CodexState) []domain.Record {
	instant, ok := timestamp(record["timestamp"])
	model := text(payload["model"])
	if model == "" {
		model = state.Model
	}
	if !ok || model == "" || isForkCopy(state, instant) {
		return nil
	}
	usage := readCodexTokenUsage(payload["usage"])
	if usage == nil || usage.Total != usage.Input+usage.Output {
		state.MalformedRecords++
		return nil
	}
	if usage.Total == 0 {
		return nil
	}
	request := codexRecord(state, instant, model, usage)
	responseID := text(payload["response_id"])
	if responseID == "" {
		state.HasRequestLedger = false
		state.AnonymousRequests = append(state.AnonymousRequests, *request)
		return nil
	}
	key, _ := json.Marshal([]string{"codex", state.SessionId, responseID})
	request.DedupeKey = string(key)
	state.HasRequestLedger = true
	state.PendingRequest = request
	previous := state.AnonymousRequests
	state.AnonymousRequests = nil
	for _, item := range previous {
		state.LastCumulativeUsage = combineCodexUsage(state.LastCumulativeUsage, requestUsage(item), 1)
	}
	state.LastCumulativeUsage = combineCodexUsage(state.LastCumulativeUsage, usage, 1)
	state.LastCumulativeAtMs = max(instant, state.LastCumulativeAtMs)
	return previous
}

// reconcileAnonymous accepts a group only when it exactly accounts for the cumulative delta.
func reconcileAnonymous(payload map[string]any, state *CodexState) []domain.Record {
	requests := state.AnonymousRequests
	state.AnonymousRequests = nil
	info := object(payload["info"])
	total := readCodexTokenUsage(info["total_token_usage"])
	last := readCodexTokenUsage(info["last_token_usage"])
	if total == nil || last == nil {
		return nil
	}
	sum := state.LastCumulativeUsage
	for _, request := range requests {
		sum = combineCodexUsage(sum, requestUsage(request), 1)
		if sum == nil {
			return nil
		}
	}
	if *sum == *total && last.tokens() == requests[len(requests)-1].Totals {
		confirmed := append([]domain.Record(nil), requests...)
		confirmed[len(confirmed)-1].QuotaBucket = text(object(payload["rate_limits"])["limit_id"])
		state.LastCumulativeUsage = total
		return confirmed
	}
	if next := combineCodexUsage(sum, last, 1); next != nil && *next == *total {
		state.LastCumulativeUsage = sum
		return requests
	}
	return nil
}

// reconcileCodexUsage bills only consistent requests and checkpoints even unbillable snapshots.
func reconcileCodexUsage(info map[string]any, instant int64, state *CodexState) *codexTokenUsage {
	last := readCodexTokenUsage(info["last_token_usage"])
	rawCumulative := info["total_token_usage"]
	hasCumulative := rawCumulative != nil
	cumulative := readCodexTokenUsage(rawCumulative)
	signature := ""
	if last != nil {
		encoded, _ := json.Marshal(last)
		signature = string(encoded)
	}
	if isForkCopy(state, instant) {
		if cumulative != nil {
			state.LastCumulativeUsage = cumulative
		} else if !hasCumulative && last != nil && signature != state.LastUsageSignature {
			state.LastCumulativeUsage = combineCodexUsage(state.LastCumulativeUsage, last, 1)
		}
		state.LastUsageSignature = signature
		return nil
	}
	previous := state.LastCumulativeUsage
	isRewind := cumulative != nil && previous != nil && (cumulative.Input < previous.Input || cumulative.Output < previous.Output || cumulative.Cached < previous.Cached || cumulative.Creation < previous.Creation || cumulative.Reasoning < previous.Reasoning || cumulative.Total < previous.Total)
	isLater := instant > state.LastCumulativeAtMs
	if cumulative != nil && last != nil && *last == *cumulative && last.Total > 0 && state.LastStartAtMs == instant && state.LastStartSignature == signature && previous != nil && *previous != *cumulative {
		return nil
	}
	if isRewind && !isLater && (instant < state.LastCumulativeAtMs || last == nil || (*last != *cumulative && last.Input+last.Output != 0)) {
		return nil
	}
	if cumulative != nil {
		state.LastCumulativeUsage = cumulative
		state.LastCumulativeAtMs = max(state.LastCumulativeAtMs, instant)
	}
	if state.HasRequestLedger {
		state.LastUsageSignature = signature
		return nil
	}
	if last == nil || (hasCumulative && cumulative == nil) {
		state.MalformedRecords++
		return nil
	}
	if last.Input == 0 && last.Output == 0 {
		state.LastUsageSignature = ""
		state.LastStartAtMs = 0
		return nil
	}
	if cumulative != nil && previous != nil && *cumulative == *previous {
		return nil
	}
	if last.Total != last.Input+last.Output {
		state.MalformedRecords++
		return nil
	}
	if cumulative != nil {
		prefix := combineCodexUsage(cumulative, last, -1)
		isReconciled := prefix != nil && (previous == nil || *prefix == *previous || isRewind && isLater)
		if *cumulative == *last {
			state.LastStartAtMs, state.LastStartSignature = instant, signature
		}
		if *cumulative != *last && !isReconciled {
			state.MalformedRecords++
			return nil
		}
	} else {
		if signature == state.LastUsageSignature {
			return nil
		}
		advanced := combineCodexUsage(previous, last, 1)
		if advanced == nil {
			state.MalformedRecords++
			return nil
		}
		state.LastCumulativeUsage = advanced
	}
	state.LastUsageSignature = signature
	return last
}
