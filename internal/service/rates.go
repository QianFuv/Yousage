package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
	"yousage/internal/accounting"
	"yousage/internal/refresh"
	"yousage/internal/remote"
)

// ratesUrl is the models.dev catalog, which also prices models served through gateways and other providers.
const ratesUrl = "https://models.dev/api.json"

// RateSnapshot retains public prices with their persisted provenance.
type RateSnapshot struct {
	Rates           accounting.RateTable `json:"rates"`
	FetchedAtMs     int64                `json:"fetchedAtMs"`
	HasContextTiers bool                 `json:"hasContextTiers,omitempty"`
	Source          string               `json:"source"`
	IsFresh         bool                 `json:"-"`
	encodedRates    json.RawMessage
}

// savedRateCache avoids decoding unchanged persisted prices.
type savedRateCache struct {
	revision int64
	value    RateSnapshot
}

func (snapshot RateSnapshot) Provenance(now time.Time) remote.Pricing {
	value := remote.Pricing{Status: "unavailable", Source: ratesUrl, KnownModels: len(snapshot.Rates)}
	if len(snapshot.Rates) > 0 {
		value.Status = "cached"
		if snapshot.IsFresh && now.Sub(time.UnixMilli(snapshot.FetchedAtMs)) < 24*time.Hour {
			value.Status = "fresh"
		}
		instant := time.UnixMilli(snapshot.FetchedAtMs).UTC().Format(time.RFC3339Nano)
		value.FetchedAt = &instant
	}
	return value
}

// Rates reuses persisted prices until their setting revision changes.
// An unavailable optional cache yields an empty price table.
func (service *Service) Rates(ctx context.Context) RateSnapshot {
	if current := service.rates.Snapshot("public"); current.HasValue {
		value := current.Value
		if value.encodedRates == nil {
			value.encodedRates, _ = json.Marshal(value.Rates)
		}
		value.IsFresh = current.Error == nil
		return value
	}
	service.rateMutex.Lock()
	defer service.rateMutex.Unlock()
	revision, err := service.Store.SettingRevision(ctx, "public-model-rates")
	if err != nil {
		return RateSnapshot{Rates: accounting.RateTable{}}
	}
	if service.savedRates.value.Rates != nil && service.savedRates.revision == revision {
		return service.savedRates.value
	}
	value := RateSnapshot{Rates: accounting.RateTable{}}
	revision, err = service.Store.ReadSetting(ctx, "public-model-rates", &value)
	if err != nil {
		return RateSnapshot{Rates: accounting.RateTable{}}
	}
	value.encodedRates, _ = json.Marshal(value.Rates)
	service.savedRates = savedRateCache{revision: revision, value: value}
	return value
}

// noteRateModels tracks only billable model names observed during incremental scans.
func (service *Service) noteRateModels(models map[string]bool) {
	service.rateMutex.Lock()
	defer service.rateMutex.Unlock()
	if service.rateModels == nil {
		service.rateModels = map[string]time.Time{}
	}
	for model := range models {
		if _, exists := service.rateModels[model]; !exists {
			service.rateModels[model] = time.Time{}
		}
	}
}

// shouldRefreshEarly retries missing prices hourly after a successful catalog fetch.
func (service *Service) shouldRefreshEarly(current RateSnapshot, now time.Time) bool {
	service.rateMutex.Lock()
	defer service.rateMutex.Unlock()
	if now.Sub(service.lastRateAttempt) < time.Minute {
		return false
	}
	shouldRefresh := !current.HasContextTiers
	for model, next := range service.rateModels {
		if accounting.LookupRate(current.Rates, model) != nil {
			delete(service.rateModels, model)
		} else if !now.Before(next) {
			shouldRefresh = true
		}
	}
	return shouldRefresh
}

// RefreshRates honors persisted freshness, retains failed rates and respects deferred notifications.
func (service *Service) RefreshRates(ctx context.Context, request refresh.Request) error {
	current := service.Rates(ctx)
	now := service.Now()
	age := now.Sub(time.UnixMilli(current.FetchedAtMs))
	if len(current.Rates) > 0 && current.Source == ratesUrl {
		if age < time.Minute {
			return nil
		}
		if !request.IsManual && age < 24*time.Hour {
			if !request.IsAutoEnabled || (!request.IsBackground && (!request.IsVisible || !request.IsUsagePage)) || !service.shouldRefreshEarly(current, now) {
				return nil
			}
			request.IsManual = true
		}
	}
	_, err := service.rates.Run(ctx, "public", request, func(owner context.Context) (RateSnapshot, error) {
		service.rateMutex.Lock()
		service.lastRateAttempt = now
		service.rateMutex.Unlock()
		owner, cancelOwner := context.WithCancel(owner)
		stop := context.AfterFunc(service.owner, cancelOwner)
		defer stop()
		defer cancelOwner()
		deadline, cancel := context.WithTimeout(owner, 10*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(deadline, http.MethodGet, ratesUrl, nil)
		if err != nil {
			return RateSnapshot{}, err
		}
		client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("price redirects are not allowed") }}
		if service.RateClient != nil {
			client = *service.RateClient
		}
		response, err := client.Do(request)
		if err != nil {
			return RateSnapshot{}, errors.New("Public model prices could not be refreshed. Cached prices are retained.")
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return RateSnapshot{}, errors.New("Public model prices are unavailable.")
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, 16*1024*1024+1))
		if err != nil || len(data) > 16*1024*1024 {
			return RateSnapshot{}, errors.New("Public model price document could not be read.")
		}
		rates, err := accounting.ParseModelsDevCatalog(data)
		if err != nil || len(rates) == 0 {
			return RateSnapshot{}, errors.New("Public model price document is invalid.")
		}
		fetched := service.Now()
		value := RateSnapshot{Rates: rates, FetchedAtMs: fetched.UnixMilli(), Source: ratesUrl, IsFresh: true, HasContextTiers: true}
		service.rateMutex.Lock()
		for model := range service.rateModels {
			if accounting.LookupRate(rates, model) != nil {
				delete(service.rateModels, model)
			} else {
				service.rateModels[model] = fetched.Add(time.Hour)
			}
		}
		service.rateMutex.Unlock()
		value.encodedRates, _ = json.Marshal(value.Rates)
		var previous RateSnapshot
		revision, _ := service.Store.ReadSetting(owner, "public-model-rates", &previous)
		_, _ = service.Store.WriteSetting(owner, "public-model-rates", revision, value)
		if ctx.Value(deferredUsageInvalidationKey{}) != true {
			service.emit("usage-invalidated", nil)
		}
		return value, nil
	})
	if errors.Is(err, refresh.ErrSkipped) {
		return nil
	}
	return err
}
