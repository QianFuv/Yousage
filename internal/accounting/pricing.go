// Package accounting implements the pinned t3code pricing and aggregation rules.
package accounting

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"yousage/internal/domain"
)

type TokenRates struct{ Input, Output, CacheRead, CacheCreation float64 }
type ModelRate struct {
	TokenRates
	Fast, Ultrafast *TokenRates
	Tiers           []ContextRate `json:"tiers,omitempty"`
}

// ContextRate applies to an entire request above the given input token count.
type ContextRate struct {
	Above int64
	TokenRates
}

type catalogPrice struct {
	Input      *float64 `json:"input"`
	Output     *float64 `json:"output"`
	CacheRead  *float64 `json:"cache_read"`
	CacheWrite *float64 `json:"cache_write"`
}

func (price catalogPrice) rates() (TokenRates, bool) {
	if !validPrice(price.Input) || !validPrice(price.Output) {
		return TokenRates{}, false
	}
	read, write := *price.Input, *price.Input
	if validPrice(price.CacheRead) {
		read = *price.CacheRead
	}
	if validPrice(price.CacheWrite) {
		write = *price.CacheWrite
	}
	return TokenRates{*price.Input / 1e6, *price.Output / 1e6, read / 1e6, write / 1e6}, true
}

type RateTable map[string]ModelRate
type CategoryCost struct {
	Input      float64 `json:"input"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	Output     float64 `json:"output"`
}
type PricedUsage struct {
	CostUsd         float64       `json:"costUsd"`
	CostSource      string        `json:"costSource"`
	CategoryCostUsd *CategoryCost `json:"categoryCostUsd,omitempty"`
	SpeedPremiumUsd float64       `json:"speedPremiumUsd"`
}

// FirstPartyProviders lists models.dev providers that publish their own models' list prices, in priority order.
var FirstPartyProviders = []string{"openai", "anthropic", "google", "xai", "deepseek", "mistral", "moonshotai", "zai", "alibaba", "minimax", "meta", "cohere"}

// ParseModelsDevCatalog reads the models.dev catalog into per-token rates keyed by lowercase bare model ID.
//
// The catalog lists the same model under many providers, often at reseller
// prices. A first-party provider's own list price wins; otherwise the price
// most providers agree on is used, ties going to the alphabetically first
// provider. Missing cache rates fall back to the input rate.
func ParseModelsDevCatalog(data []byte) (RateTable, error) {
	var catalog map[string]struct {
		Models map[string]struct {
			Cost *struct {
				catalogPrice
				Tiers []struct {
					catalogPrice
					Tier struct {
						Type string `json:"type"`
						Size int64  `json:"size"`
					} `json:"tier"`
				} `json:"tiers"`
			} `json:"cost"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		return nil, err
	}
	type listing struct {
		provider string
		rate     ModelRate
	}
	listings := map[string][]listing{}
	providers := make([]string, 0, len(catalog))
	for provider := range catalog {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	for _, provider := range providers {
		for id, model := range catalog[provider].Models {
			cost := model.Cost
			key := bareName(strings.ToLower(strings.TrimSpace(id)))
			if cost == nil || key == "" {
				continue
			}
			base, ok := cost.rates()
			if !ok {
				continue
			}
			rate := ModelRate{TokenRates: base}
			for _, tier := range cost.Tiers {
				if prices, ok := tier.rates(); ok && tier.Tier.Type == "context" && tier.Tier.Size > 0 {
					rate.Tiers = append(rate.Tiers, ContextRate{Above: tier.Tier.Size, TokenRates: prices})
				}
			}
			listings[key] = append(listings[key], listing{strings.ToLower(provider), rate})
		}
	}
	priority := map[string]int{}
	for index, provider := range FirstPartyProviders {
		priority[provider] = index + 1
	}
	table := RateTable{}
	for key, candidates := range listings {
		sort.SliceStable(candidates, func(first, second int) bool { return candidates[first].provider < candidates[second].provider })
		best, bestRank := -1, 0
		for index, candidate := range candidates {
			if rank := priority[candidate.provider]; rank > 0 && (best < 0 || rank < bestRank) {
				best, bestRank = index, rank
			}
		}
		if best < 0 {
			bestCount := 0
			for index, candidate := range candidates {
				count := 0
				for _, other := range candidates {
					if sameRate(candidate.rate, other.rate) {
						count++
					}
				}
				if count > bestCount {
					best, bestCount = index, count
				}
			}
		}
		table[key] = candidates[best].rate
	}
	return table, nil
}

// validPrice accepts finite, non-negative catalog prices.
func validPrice(value *float64) bool {
	return value != nil && domain.Finite(*value) && *value >= 0
}

func sameRate(first, second ModelRate) bool {
	equal := func(first, second *TokenRates) bool {
		if first == nil || second == nil {
			return first == second
		}
		return *first == *second
	}
	return first.TokenRates == second.TokenRates && slices.Equal(first.Tiers, second.Tiers) && equal(first.Fast, second.Fast) && equal(first.Ultrafast, second.Ultrafast)
}
func bareName(key string) string { index := strings.LastIndex(key, "/"); return key[index+1:] }
func LookupRate(table RateTable, model string) *ModelRate {
	key := strings.ToLower(strings.TrimSpace(model))
	if index := strings.IndexByte(key, '['); index >= 0 {
		key = key[:index]
	}
	switch bareName(key) {
	case "", "<synthetic>", "synthetic", "opus", "sonnet", "haiku", "fable":
		return nil
	}
	rate, exists := table[key]
	if !exists {
		// Gateway-prefixed IDs such as "gateway/gpt-5" price as their bare model.
		rate, exists = table[bareName(key)]
	}
	if !exists {
		return nil
	}
	return &rate
}
func OverrideRates(overrides map[string]domain.PriceOverride) RateTable {
	table := RateTable{}
	for model, price := range overrides {
		read, write := price.InputCostPerMillionTokens, price.InputCostPerMillionTokens
		if price.CacheReadCostPerMillionTokens != nil {
			read = *price.CacheReadCostPerMillionTokens
		}
		if price.CacheWriteCostPerMillionTokens != nil {
			write = *price.CacheWriteCostPerMillionTokens
		}
		table[strings.TrimSpace(model)] = ModelRate{TokenRates: TokenRates{price.InputCostPerMillionTokens / 1e6, price.OutputCostPerMillionTokens / 1e6, read / 1e6, write / 1e6}}
	}
	return table
}
func ratesAt(rate ModelRate, speed string) TokenRates {
	if speed == "fast" && rate.Fast != nil {
		return *rate.Fast
	}
	if speed == "ultrafast" && rate.Ultrafast != nil {
		return *rate.Ultrafast
	}
	return rate.TokenRates
}
func categoryCost(record domain.Record, rates TokenRates) CategoryCost {
	tokens := record.Totals
	write := float64(tokens.CacheCreationTokens-record.HourWriteTokens)*rates.CacheCreation + float64(record.HourWriteTokens)*rates.Input*2
	return CategoryCost{float64(tokens.UncachedInputTokens) * rates.Input, float64(tokens.CachedInputTokens) * rates.CacheRead, write, float64(tokens.OutputTokens) * rates.Output}
}
func (cost CategoryCost) total() float64 {
	return cost.Input + cost.CacheRead + cost.CacheWrite + cost.Output
}
func recordRate(table, overrides RateTable, record domain.Record) (*ModelRate, bool) {
	model := record.Model
	if record.RateModel != "" {
		model = record.RateModel
	}
	if rate, exists := overrides[strings.TrimSpace(record.Model)]; exists {
		return &rate, true
	}
	rate := LookupRate(table, model)
	if rate == nil {
		return nil, false
	}
	return rate, false
}

// requestRate chooses context and speed prices after the shared model lookup.
func requestRate(base ModelRate, record domain.Record) ModelRate {
	input := record.Totals.UncachedInputTokens + record.Totals.CachedInputTokens + record.Totals.CacheCreationTokens
	var threshold int64
	for _, tier := range base.Tiers {
		if input > tier.Above && tier.Above > threshold {
			base.TokenRates = tier.TokenRates
			threshold = tier.Above
		}
	}
	if record.Speed == "standard" || record.Speed == "" {
		return base
	}
	model := record.RateModel
	if model == "" {
		model = record.Model
	}
	return withOfficialSpeeds(base, model, record.TimestampMs)
}

// Price computes exact request costs using model, override and reported-cost precedence.
func Price(table, overrides RateTable, record domain.Record) PricedUsage {
	rate, hasOverride := recordRate(table, overrides, record)
	return priceWithRate(rate, hasOverride, record)
}

// priceWithRate applies the original arithmetic to a resolved rate.
func priceWithRate(rate *ModelRate, hasOverride bool, record domain.Record) PricedUsage {
	reported := record.ReportedCostUsd
	if hasOverride || (reported != nil && !domain.Finite(*reported)) {
		reported = nil
	}
	if rate == nil {
		if reported != nil {
			return PricedUsage{CostUsd: *reported, CostSource: "providerReported"}
		}
		return PricedUsage{CostSource: "unpriced"}
	}
	selected := requestRate(*rate, record)
	category := categoryCost(record, ratesAt(selected, record.Speed))
	list := category.total()
	if reported != nil && list <= 0 {
		return PricedUsage{CostUsd: *reported, CostSource: "providerReported"}
	}
	cost, source, scale, premium := list, "modelPriced", 1.0, 0.0
	if record.Speed != "standard" {
		premium = list - categoryCost(record, selected.TokenRates).total()
	}
	if reported != nil {
		cost, source, scale = *reported, "providerReported", *reported/list
	}
	category.Input *= scale
	category.CacheRead *= scale
	category.CacheWrite *= scale
	category.Output *= scale
	return PricedUsage{cost, source, &category, premium * scale}
}

// CacheSavings prices cached reads against their uncached equivalent.
func CacheSavings(table, overrides RateTable, record domain.Record) float64 {
	rate, _ := recordRate(table, overrides, record)
	return savingsWithRate(rate, record)
}

// savingsWithRate preserves cache savings arithmetic for a resolved rate.
func savingsWithRate(rate *ModelRate, record domain.Record) float64 {
	if rate == nil {
		return 0
	}
	rates := ratesAt(requestRate(*rate, record), record.Speed)
	return float64(record.Totals.CachedInputTokens) * (rates.Input - rates.CacheRead)
}
func ResolveAliases(aliases map[string]string) map[string]string {
	resolved := map[string]string{}
	for model, target := range aliases {
		seen := map[string]bool{model: true}
		for {
			next, exists := aliases[target]
			if !exists {
				resolved[model] = target
				break
			}
			if seen[target] {
				break
			}
			seen[target] = true
			target = next
		}
	}
	return resolved
}

// CacheRewriteCost prices rewritten tokens above cache reads using Usage's rate resolution and speed tiers.
// Cache creation uses the write/read difference; uncached resends use the input/read difference.
func CacheRewriteCost(table, overrides RateTable, record domain.Record, tokens int64, isCreation bool) float64 {
	rate, _ := recordRate(table, overrides, record)
	return rewriteWithRate(rate, record, tokens, isCreation)
}

// rewriteWithRate prices rewritten tokens using a resolved rate.
func rewriteWithRate(rate *ModelRate, record domain.Record, tokens int64, isCreation bool) float64 {
	if rate == nil {
		return 0
	}
	rates := ratesAt(requestRate(*rate, record), record.Speed)
	difference := rates.Input - rates.CacheRead
	if isCreation {
		difference = rates.CacheCreation - rates.CacheRead
		longWrites := min(tokens, record.HourWriteTokens)
		return float64(longWrites)*max(0, 2*rates.Input-rates.CacheRead) + float64(tokens-longWrites)*max(0, difference)
	}
	return float64(tokens) * max(0, difference)
}

// Pricer memoizes rate resolution for one immutable catalog and override snapshot.
// It is owned by one aggregation and requires no shared mutable pricing state.
type Pricer struct {
	rates, overrides RateTable
	resolved         map[rateKey]resolvedRate
}

type rateKey struct{ model, rateModel string }
type resolvedRate struct {
	rate        *ModelRate
	hasOverride bool
}

// NewPricer binds exact pricing operations to a request's rates and overrides.
func NewPricer(rates, overrides RateTable) *Pricer {
	return &Pricer{rates: rates, overrides: overrides, resolved: map[rateKey]resolvedRate{}}
}

// resolve caches only model-level data shared across requests.
func (pricer *Pricer) resolve(record domain.Record) resolvedRate {
	key := rateKey{record.Model, record.RateModel}
	held, exists := pricer.resolved[key]
	if !exists {
		held.rate, held.hasOverride = recordRate(pricer.rates, pricer.overrides, record)
		pricer.resolved[key] = held
	}
	return held
}

// Price preserves request arithmetic and reported-cost precedence after rate resolution.
func (pricer *Pricer) Price(record domain.Record) PricedUsage {
	held := pricer.resolve(record)
	return priceWithRate(held.rate, held.hasOverride, record)
}

// CacheSavings reuses the resolved model while preserving exact savings arithmetic.
func (pricer *Pricer) CacheSavings(record domain.Record) float64 {
	return savingsWithRate(pricer.resolve(record).rate, record)
}

// CacheRewriteCost prices rewritten tokens with the same resolved Usage rate.
func (pricer *Pricer) CacheRewriteCost(record domain.Record, tokens int64, isCreation bool) float64 {
	return rewriteWithRate(pricer.resolve(record).rate, record, tokens, isCreation)
}
