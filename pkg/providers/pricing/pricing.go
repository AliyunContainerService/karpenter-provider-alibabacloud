/*
Copyright 2024 The Alibaba Cloud Karpenter Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package pricing

import (
	"context"
	stderrors "errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/clients"
	providererrors "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/errors"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instancetype"
	ecsutil "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/utils/ecs"
	ecs "github.com/alibabacloud-go/ecs-20140526/v5/client"
	"github.com/alibabacloud-go/tea/tea"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// PriceSource identifies where a resolved price originated.
type PriceSource string

const (
	SourceECS       PriceSource = "ecs"
	SourceEstimated PriceSource = "estimated"
)

const (
	// DefaultOnDemandStaleTTL is the soft expiry window for live on-demand prices (2x 12h refresh).
	DefaultOnDemandStaleTTL = 24 * time.Hour
	// DefaultSpotStaleTTL is the soft expiry window for live spot prices (4x 30m refresh).
	DefaultSpotStaleTTL = 2 * time.Hour
	// DefaultNegativeCacheTTL suppresses repeated lookups for unsupported types or missing spot history.
	DefaultNegativeCacheTTL = 1 * time.Hour
	// DefaultSpotDiscount scales on-demand/estimated prices when live spot pricing is unavailable,
	// guaranteeing spot offerings sort strictly cheaper than same-type on-demand offerings.
	DefaultSpotDiscount = 0.5
	// DefaultRefreshConcurrency caps worker goroutines per pricing update pass.
	// Pacing across batches is owned by the pricing controller via RequeueAfter.
	DefaultRefreshConcurrency = 5
	// DefaultMaxSpotHistoryPages caps pages fetched per DescribeSpotPriceHistory pass before
	// saving a continuation cursor for the next pass.
	DefaultMaxSpotHistoryPages = 10

	// Default system disk passed to ecs:DescribePrice. Without SystemDisk.Category, ECS defaults to
	// cloud_efficiency which 7th/8th-generation families reject with InvalidSystemDiskCategory.ValueNotSupported.
	defaultDescribePriceDiskCategory     = "cloud_essd"
	fallbackDescribePriceDiskCategory    = "cloud_efficiency"
	defaultDescribePriceDiskSizeGiB      = int32(20)
	errCodeInvalidSystemDiskCategory     = "InvalidSystemDiskCategory.ValueNotSupported"
	errCodeInstanceTypeNotSupportDiskCat = "InvalidInstanceType.NotSupportDiskCategory"

	// Heuristic CNY/hour estimation weights aligned with Alibaba Cloud China pay-as-you-go rates.
	estimatedCNYPerVCPU = 0.12
	estimatedCNYPerGiB  = 0.015
	estimatedCNYPerGPU  = 10.0
	estimatedMinPrice   = 0.01
	unknownSizeSentinel = 1_000_000.0
	cnyToUSDRate        = 1.0 / 7.2
	cnyToJPYRate        = 21.0

	maxConsecutiveThrottles = 3
	maxSpotRecordAge        = 24 * time.Hour
	// spotHistoryLookback bounds each DescribeSpotPriceHistory query to 1h to keep cross-AZ
	// pagination small (Spot refresh runs every 30m with 2h soft TTL, and ECS emits hourly
	// price points per zone; any truncated query is resumed via spotCursor).
	spotHistoryLookback = 1 * time.Hour
)

// ErrThrottled is returned when background pricing refresh trips the throttling circuit breaker.
var ErrThrottled = stderrors.New("ecs pricing refresh throttled")

// PriceEntry stores a cached hourly price for an offering.
type PriceEntry struct {
	Hourly    float64
	Currency  string
	Source    PriceSource
	UpdatedAt time.Time
}

type spotKey struct {
	instanceType string
	zoneID       string
}

type negCacheKey struct {
	instanceType string
	capacityType string
}

type spotCursor struct {
	offset int32
	start  time.Time
	end    time.Time
}

type pricingSnapshot struct {
	currency    string
	onDemand    map[string]PriceEntry
	spot        map[spotKey]PriceEntry
	spotTypes   map[string]time.Time // instanceType -> last complete spot refresh timestamp
	spotCursors map[string]spotCursor
	negCache    map[negCacheKey]time.Time
}

func (s *pricingSnapshot) clone() *pricingSnapshot {
	next := &pricingSnapshot{
		currency:    s.currency,
		onDemand:    make(map[string]PriceEntry, len(s.onDemand)),
		spot:        make(map[spotKey]PriceEntry, len(s.spot)),
		spotTypes:   make(map[string]time.Time, len(s.spotTypes)),
		spotCursors: make(map[string]spotCursor, len(s.spotCursors)),
		negCache:    make(map[negCacheKey]time.Time, len(s.negCache)),
	}
	for k, v := range s.onDemand {
		next.onDemand[k] = v
	}
	for k, v := range s.spot {
		next.spot[k] = v
	}
	for k, v := range s.spotTypes {
		next.spotTypes[k] = v
	}
	for k, v := range s.spotCursors {
		next.spotCursors[k] = v
	}
	for k, v := range s.negCache {
		next.negCache[k] = v
	}
	return next
}

// Option customizes a pricing Provider.
type Option func(*Provider)

// WithStaticDefaultRegionFallback is retained for option compatibility.
// Uncached instance types now use currency-aligned resource estimation directly.
func WithStaticDefaultRegionFallback(_ bool) Option {
	return func(*Provider) {}
}

// WithOnDemandStaleTTL configures the soft expiry TTL for live on-demand prices.
func WithOnDemandStaleTTL(ttl time.Duration) Option {
	return func(p *Provider) {
		if ttl > 0 {
			p.onDemandStaleTTL = ttl
		}
	}
}

// WithSpotStaleTTL configures the soft expiry TTL for live spot prices.
func WithSpotStaleTTL(ttl time.Duration) Option {
	return func(p *Provider) {
		if ttl > 0 {
			p.spotStaleTTL = ttl
		}
	}
}

// WithConcurrency configures the max concurrent ECS pricing workers.
func WithConcurrency(n int) Option {
	return func(p *Provider) {
		if n >= 1 {
			p.concurrency = n
		}
	}
}

// WithMaxSpotHistoryPages configures the maximum pages fetched per UpdateSpotPricing pass
// before saving a continuation cursor (intended for tuning and tests).
func WithMaxSpotHistoryPages(n int) Option {
	return func(p *Provider) {
		if n >= 1 {
			p.maxSpotHistoryPages = n
		}
	}
}

// WithClock overrides the clock used for TTL calculations (intended for tests).
func WithClock(now func() time.Time) Option {
	return func(p *Provider) {
		if now != nil {
			p.now = now
		}
	}
}

// Provider manages Alibaba Cloud ECS on-demand and spot pricing with an in-memory snapshot,
// 2-tier fallback resolution (live ECS -> resource heuristic), and bounded concurrent refresh.
// Pacing and retry backoff are owned by the pricing controller via RequeueAfter.
type Provider struct {
	region              string
	ecsClient           clients.ECSClient
	onDemandStaleTTL    time.Duration
	spotStaleTTL        time.Duration
	negativeCacheTTL    time.Duration
	concurrency         int
	maxSpotHistoryPages int
	now                 func() time.Time

	mu       sync.RWMutex
	snapshot *pricingSnapshot
}

// NewProvider creates a new pricing provider.
func NewProvider(region string, ecsClient clients.ECSClient, opts ...Option) *Provider {
	p := &Provider{
		region:              region,
		ecsClient:           ecsClient,
		onDemandStaleTTL:    DefaultOnDemandStaleTTL,
		spotStaleTTL:        DefaultSpotStaleTTL,
		negativeCacheTTL:    DefaultNegativeCacheTTL,
		concurrency:         DefaultRefreshConcurrency,
		maxSpotHistoryPages: DefaultMaxSpotHistoryPages,
		now:                 time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	p.snapshot = &pricingSnapshot{
		onDemand:    make(map[string]PriceEntry),
		spot:        make(map[spotKey]PriceEntry),
		spotTypes:   make(map[string]time.Time),
		spotCursors: make(map[string]spotCursor),
		negCache:    make(map[negCacheKey]time.Time),
	}
	return p
}

// ResolvePrice returns a strictly positive hourly price for (it, zoneID, capacityType)
// using an O(1) in-memory 2-tier fallback chain:
//
//	Level 1: Live ECS API snapshot (within stale TTL)
//	Level 2: Resource-based heuristic estimate (CPU + Memory + GPU, currency-aligned)
//
// For spot offerings without a live spot price, a live on-demand price (when fresh) is
// discounted by DefaultSpotDiscount before falling back to the discounted resource estimate.
// ResolvePrice never performs network I/O and never returns <= 0.
func (p *Provider) ResolvePrice(it *instancetype.InstanceType, zoneID, capacityType string) (float64, PriceSource) {
	if p == nil {
		base := EstimateOnDemandPrice(it)
		if capacityType == v1alpha1.CapacityTypeSpot {
			return normalizeHourly(base * DefaultSpotDiscount), SourceEstimated
		}
		return base, SourceEstimated
	}

	now := p.now()
	p.mu.RLock()
	snap := p.snapshot
	p.mu.RUnlock()

	if it == nil {
		return unknownSizeSentinel, SourceEstimated
	}

	if capacityType == v1alpha1.CapacityTypeSpot {
		// Level 1: live spot price for (instanceType, zoneID)
		if entry, ok := snap.spot[spotKey{instanceType: it.Name, zoneID: zoneID}]; ok &&
			entry.Hourly > 0 && now.Sub(entry.UpdatedAt) <= p.spotStaleTTL {
			return entry.Hourly, entry.Source
		}
		// Live on-demand price * spot discount (keeps spot strictly cheaper than same-type OD)
		if od, src, ok := p.lookupLiveOnDemand(snap, it.Name, now); ok {
			return normalizeHourly(od * DefaultSpotDiscount), src
		}
		// Level 2: resource heuristic * spot discount (currency-aligned)
		est := scaleFallbackForCurrency(EstimateOnDemandPrice(it), snap.currency)
		return normalizeHourly(est * DefaultSpotDiscount), SourceEstimated
	}

	// On-demand path
	if od, src, ok := p.lookupLiveOnDemand(snap, it.Name, now); ok {
		return od, src
	}
	est := scaleFallbackForCurrency(EstimateOnDemandPrice(it), snap.currency)
	return est, SourceEstimated
}

func (p *Provider) lookupLiveOnDemand(snap *pricingSnapshot, instanceType string, now time.Time) (float64, PriceSource, bool) {
	if entry, ok := snap.onDemand[instanceType]; ok &&
		entry.Hourly > 0 && now.Sub(entry.UpdatedAt) <= p.onDemandStaleTTL {
		return entry.Hourly, entry.Source, true
	}
	return 0, "", false
}

// OnDemandPrice returns the currently cached fresh live on-demand price for instanceType.
func (p *Provider) OnDemandPrice(instanceType string) (float64, bool) {
	if p == nil || instanceType == "" {
		return 0, false
	}
	now := p.now()
	p.mu.RLock()
	snap := p.snapshot
	p.mu.RUnlock()
	price, _, ok := p.lookupLiveOnDemand(snap, instanceType, now)
	return price, ok
}

// SpotPrice returns the currently cached fresh live spot price for (instanceType, zoneID).
func (p *Provider) SpotPrice(instanceType, zoneID string) (float64, bool) {
	if p == nil || instanceType == "" || zoneID == "" {
		return 0, false
	}
	now := p.now()
	p.mu.RLock()
	snap := p.snapshot
	p.mu.RUnlock()
	if entry, ok := snap.spot[spotKey{instanceType: instanceType, zoneID: zoneID}]; ok &&
		entry.Hourly > 0 && now.Sub(entry.UpdatedAt) <= p.spotStaleTTL {
		return entry.Hourly, true
	}
	return 0, false
}

// NeedsOnDemandRefresh reports whether instanceType has no fresh live on-demand price
// and is not suppressed by the negative cache.
func (p *Provider) NeedsOnDemandRefresh(instanceType string) bool {
	if p == nil || instanceType == "" {
		return false
	}
	now := p.now()
	p.mu.RLock()
	snap := p.snapshot
	p.mu.RUnlock()
	if expiry, neg := snap.negCache[negCacheKey{instanceType: instanceType, capacityType: v1alpha1.CapacityTypeOnDemand}]; neg && now.Before(expiry) {
		return false
	}
	entry, ok := snap.onDemand[instanceType]
	return !ok || entry.Hourly <= 0 || now.Sub(entry.UpdatedAt) > p.onDemandStaleTTL
}

// NeedsSpotRefresh reports whether instanceType has no fresh complete live spot refresh
// (or has an unfinished pagination cursor) and is not suppressed by the negative cache.
func (p *Provider) NeedsSpotRefresh(instanceType string) bool {
	if p == nil || instanceType == "" {
		return false
	}
	now := p.now()
	p.mu.RLock()
	snap := p.snapshot
	p.mu.RUnlock()
	if expiry, neg := snap.negCache[negCacheKey{instanceType: instanceType, capacityType: v1alpha1.CapacityTypeSpot}]; neg && now.Before(expiry) {
		return false
	}
	if cur, hasCur := snap.spotCursors[instanceType]; hasCur && cur.offset > 0 && now.Sub(cur.end) <= p.spotStaleTTL {
		return true
	}
	ts, ok := snap.spotTypes[instanceType]
	return !ok || now.Sub(ts) > p.spotStaleTTL
}

// HasSpotCursor reports whether instanceType has a saved continuation cursor from a
// truncated DescribeSpotPriceHistory pass.
func (p *Provider) HasSpotCursor(instanceType string) bool {
	if p == nil || instanceType == "" {
		return false
	}
	now := p.now()
	p.mu.RLock()
	snap := p.snapshot
	p.mu.RUnlock()
	cur, ok := snap.spotCursors[instanceType]
	return ok && cur.offset > 0 && now.Sub(cur.end) <= p.spotStaleTTL
}

// EstimateOnDemandPrice computes a strictly positive, monotonic CNY/hour baseline estimate
// from CPU, memory, and GPU capacity. Types with missing CPU or Memory receive a large
// sentinel so unknown sizes always sort last.
func EstimateOnDemandPrice(it *instancetype.InstanceType) float64 {
	if it == nil || it.CPU == nil || it.Memory == nil {
		return unknownSizeSentinel
	}
	cpu := it.CPU.AsApproximateFloat64()
	memGiB := it.Memory.AsApproximateFloat64() / (1024 * 1024 * 1024)
	gpu := 0.0
	if it.GPU != nil && it.GPU.Count != nil {
		gpu = it.GPU.Count.AsApproximateFloat64()
	}
	est := cpu*estimatedCNYPerVCPU + memGiB*estimatedCNYPerGiB + gpu*estimatedCNYPerGPU
	if est < estimatedMinPrice {
		est = estimatedMinPrice
	}
	return normalizeHourly(est)
}

func scaleFallbackForCurrency(cnyHourly float64, accountCurrency string) float64 {
	switch strings.ToUpper(strings.TrimSpace(accountCurrency)) {
	case "USD":
		scaled := cnyHourly * cnyToUSDRate
		if scaled < 0.0001 {
			scaled = 0.0001
		}
		return normalizeHourly(scaled)
	case "JPY":
		return normalizeHourly(cnyHourly * cnyToJPYRate)
	default:
		return normalizeHourly(cnyHourly)
	}
}

func (p *Provider) buildDescribePriceRequest(instanceType, diskCategory string) *ecs.DescribePriceRequest {
	return &ecs.DescribePriceRequest{
		RegionId:            tea.String(p.region),
		ResourceType:        tea.String("instance"),
		InstanceType:        tea.String(instanceType),
		PriceUnit:           tea.String("Hour"),
		Period:              tea.Int32(1),
		Platform:            tea.String("Linux"),
		InstanceNetworkType: tea.String("vpc"),
		IoOptimized:         tea.String("optimized"),
		SpotStrategy:        tea.String(ecsutil.SpotStrategyNoSpot),
		SystemDisk: &ecs.DescribePriceRequestSystemDisk{
			Category: tea.String(diskCategory),
			Size:     tea.Int32(defaultDescribePriceDiskSizeGiB),
		},
	}
}

// UpdateOnDemandPricing queries ecs:DescribePrice for the specified instance types with
// bounded concurrency, negative caching, and a throttling circuit breaker.
// Pacing across batches is owned by the pricing controller via RequeueAfter.
func (p *Provider) UpdateOnDemandPricing(ctx context.Context, instanceTypes []string) error {
	if p == nil || p.ecsClient == nil {
		return nil
	}
	now := p.now()
	p.mu.RLock()
	snap := p.snapshot
	p.mu.RUnlock()

	targets := filterNegativeCached(uniqueSorted(instanceTypes), v1alpha1.CapacityTypeOnDemand, snap.negCache, now)
	if len(targets) == 0 {
		return nil
	}

	logger := log.FromContext(ctx)
	roundCtx, roundCancel := context.WithCancel(ctx)
	defer roundCancel()

	var (
		mu                   sync.Mutex
		updates              = make(map[string]PriceEntry, len(targets))
		negUpdates           = make(map[negCacheKey]time.Time)
		detectedCurrency     = snap.currency
		consecutiveThrottles atomic.Int32
		throttled            atomic.Bool
		permissionDenied     atomic.Bool
	)

	sem := make(chan struct{}, p.concurrency)
	var wg sync.WaitGroup

loop:
	for _, itName := range targets {
		select {
		case <-roundCtx.Done():
			break loop
		case sem <- struct{}{}:
		}
		if roundCtx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(instanceType string) {
			defer wg.Done()
			defer func() { <-sem }()
			if roundCtx.Err() != nil {
				return
			}

			resp, err := p.ecsClient.DescribePrice(roundCtx, p.buildDescribePriceRequest(instanceType, defaultDescribePriceDiskCategory))
			if err != nil && roundCtx.Err() == nil && isInvalidSystemDiskCategoryError(err) {
				resp, err = p.ecsClient.DescribePrice(roundCtx, p.buildDescribePriceRequest(instanceType, fallbackDescribePriceDiskCategory))
			}
			if err != nil {
				if roundCtx.Err() != nil {
					return
				}
				if providererrors.IsPermissionError(err) {
					if permissionDenied.CompareAndSwap(false, true) {
						logger.Info("ECS DescribePrice permission denied; falling back to estimated pricing (grant ecs:DescribePrice to enable live pricing)",
							"region", p.region, "error", err.Error())
						roundCancel()
					}
					return
				}
				if providererrors.IsThrottlingError(err) {
					if consecutiveThrottles.Add(1) >= maxConsecutiveThrottles {
						if throttled.CompareAndSwap(false, true) {
							logger.Info("ECS DescribePrice throttled repeatedly; aborting remaining calls in this round",
								"region", p.region, "instanceType", instanceType)
							roundCancel()
						}
					}
					return
				}
				consecutiveThrottles.Store(0)
				if strings.Contains(err.Error(), providererrors.ErrCodeInvalidInstanceType) ||
					strings.Contains(err.Error(), providererrors.ErrCodeResourceTypeNotSupported) {
					mu.Lock()
					negUpdates[negCacheKey{instanceType: instanceType, capacityType: v1alpha1.CapacityTypeOnDemand}] = p.now().Add(p.negativeCacheTTL)
					mu.Unlock()
					return
				}
				logger.V(1).Info("failed to describe on-demand price", "instanceType", instanceType, "error", err.Error())
				return
			}

			consecutiveThrottles.Store(0)
			entry, ok := parseOnDemandPrice(resp, p.now())
			if !ok {
				return
			}

			mu.Lock()
			if detectedCurrency == "" {
				detectedCurrency = entry.Currency
			}
			if strings.EqualFold(entry.Currency, detectedCurrency) {
				updates[instanceType] = entry
			}
			mu.Unlock()
		}(itName)
	}
	wg.Wait()

	if len(updates) > 0 || len(negUpdates) > 0 {
		p.mu.Lock()
		next := p.snapshot.clone()
		if next.currency == "" && detectedCurrency != "" {
			next.currency = detectedCurrency
		}
		for k, v := range updates {
			if next.currency == "" || strings.EqualFold(v.Currency, next.currency) {
				next.onDemand[k] = v
			}
		}
		for k, expiry := range negUpdates {
			next.negCache[k] = expiry
		}
		pruneExpiredNegCache(next.negCache, p.now())
		p.snapshot = next
		p.mu.Unlock()
		logger.V(1).Info("updated on-demand pricing snapshot", "updated", len(updates), "currency", next.currency)
	}

	if throttled.Load() {
		return ErrThrottled
	}
	return nil
}

// UpdateSpotPricing queries ecs:DescribeSpotPriceHistory once per spot-capable instanceType
// (omitting ZoneId so a single call returns latest spot prices across all zones in the region),
// with bounded concurrency, negative caching, pagination cursor continuation, and a throttling
// circuit breaker. Pacing across batches is owned by the pricing controller via RequeueAfter.
func (p *Provider) UpdateSpotPricing(ctx context.Context, instanceTypes []string) error {
	if p == nil || p.ecsClient == nil {
		return nil
	}
	now := p.now()
	p.mu.RLock()
	snap := p.snapshot
	p.mu.RUnlock()

	targets := filterNegativeCached(uniqueSorted(instanceTypes), v1alpha1.CapacityTypeSpot, snap.negCache, now)
	if len(targets) == 0 {
		return nil
	}

	logger := log.FromContext(ctx)
	roundCtx, roundCancel := context.WithCancel(ctx)
	defer roundCancel()

	var (
		mu                   sync.Mutex
		spotUpdates          = make(map[spotKey]PriceEntry)
		refreshedTypes       = make(map[string]time.Time)
		cursorUpdates        = make(map[string]spotCursor)
		clearedCursors       = make(map[string]struct{})
		negUpdates           = make(map[negCacheKey]time.Time)
		detectedCurrency     = snap.currency
		consecutiveThrottles atomic.Int32
		throttled            atomic.Bool
		permissionDenied     atomic.Bool
	)

	sem := make(chan struct{}, p.concurrency)
	var wg sync.WaitGroup

loop:
	for _, itName := range targets {
		select {
		case <-roundCtx.Done():
			break loop
		case sem <- struct{}{}:
		}
		if roundCtx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(instanceType string) {
			defer wg.Done()
			defer func() { <-sem }()
			if roundCtx.Err() != nil {
				return
			}

			var (
				start        time.Time
				end          time.Time
				offset       int32
				resumed      bool
				truncated    bool
				latestByZone = make(map[string]spotRecord)
				pageCurrency string
			)
			if cur, hasCur := snap.spotCursors[instanceType]; hasCur && cur.offset > 0 && now.Sub(cur.end) <= p.spotStaleTTL {
				start = cur.start
				end = cur.end
				offset = cur.offset
				resumed = true
			} else {
				end = p.now().UTC()
				start = end.Add(-spotHistoryLookback)
			}

			for page := 0; page < p.maxSpotHistoryPages; page++ {
				if roundCtx.Err() != nil {
					return
				}
				req := &ecs.DescribeSpotPriceHistoryRequest{
					RegionId:     tea.String(p.region),
					InstanceType: tea.String(instanceType),
					NetworkType:  tea.String("vpc"),
					OSType:       tea.String("linux"),
					IoOptimized:  tea.String("optimized"),
					StartTime:    tea.String(start.Format(time.RFC3339)),
					EndTime:      tea.String(end.Format(time.RFC3339)),
				}
				if offset > 0 {
					req.Offset = tea.Int32(offset)
				}
				resp, err := p.ecsClient.DescribeSpotPriceHistory(roundCtx, req)
				if err != nil {
					if roundCtx.Err() != nil {
						return
					}
					if providererrors.IsPermissionError(err) {
						if permissionDenied.CompareAndSwap(false, true) {
							logger.Info("ECS DescribeSpotPriceHistory permission denied; falling back to discounted on-demand/estimated pricing (grant ecs:DescribeSpotPriceHistory to enable live spot pricing)",
								"region", p.region, "error", err.Error())
							roundCancel()
						}
						return
					}
					if providererrors.IsThrottlingError(err) {
						if consecutiveThrottles.Add(1) >= maxConsecutiveThrottles {
							if throttled.CompareAndSwap(false, true) {
								logger.Info("ECS DescribeSpotPriceHistory throttled repeatedly; aborting remaining calls in this round",
									"region", p.region, "instanceType", instanceType)
								roundCancel()
							}
						}
						return
					}
					consecutiveThrottles.Store(0)
					if strings.Contains(err.Error(), providererrors.ErrCodeInvalidInstanceType) ||
						strings.Contains(err.Error(), providererrors.ErrCodeResourceTypeNotSupported) {
						mu.Lock()
						negUpdates[negCacheKey{instanceType: instanceType, capacityType: v1alpha1.CapacityTypeSpot}] = p.now().Add(p.negativeCacheTTL)
						clearedCursors[instanceType] = struct{}{}
						mu.Unlock()
						return
					}
					logger.V(1).Info("failed to describe spot price history", "instanceType", instanceType, "error", err.Error())
					return
				}

				consecutiveThrottles.Store(0)
				if resp != nil && resp.Body != nil && resp.Body.Currency != nil && *resp.Body.Currency != "" {
					pageCurrency = strings.ToUpper(strings.TrimSpace(*resp.Body.Currency))
				}
				collectLatestSpotRecords(resp, instanceType, end, latestByZone)

				if resp == nil || resp.Body == nil || resp.Body.NextOffset == nil || *resp.Body.NextOffset <= 0 {
					truncated = false
					break
				}
				offset = *resp.Body.NextOffset
				if page == p.maxSpotHistoryPages-1 {
					truncated = true
				}
			}

			ts := p.now()
			mu.Lock()
			defer mu.Unlock()
			if truncated {
				logger.Info("spot price history pagination truncated before reaching final page; saving continuation cursor",
					"instanceType", instanceType,
					"pages", p.maxSpotHistoryPages,
					"nextOffset", offset,
					"zonesCollected", len(latestByZone))
				cursorUpdates[instanceType] = spotCursor{offset: offset, start: start, end: end}
			} else {
				clearedCursors[instanceType] = struct{}{}
			}
			if len(latestByZone) == 0 {
				if !truncated && !resumed {
					negUpdates[negCacheKey{instanceType: instanceType, capacityType: v1alpha1.CapacityTypeSpot}] = ts.Add(p.negativeCacheTTL)
				} else if !truncated && resumed {
					refreshedTypes[instanceType] = ts
				}
				return
			}
			currency := pageCurrency
			if currency == "" {
				currency = detectedCurrency
			}
			if currency == "" {
				currency = "CNY"
			}
			if detectedCurrency == "" {
				detectedCurrency = currency
			}
			if !strings.EqualFold(currency, detectedCurrency) {
				return
			}
			for zoneID, rec := range latestByZone {
				spotUpdates[spotKey{instanceType: instanceType, zoneID: zoneID}] = PriceEntry{
					Hourly:    normalizeHourly(rec.price),
					Currency:  currency,
					Source:    SourceECS,
					UpdatedAt: ts,
				}
			}
			if !truncated {
				refreshedTypes[instanceType] = ts
			}
		}(itName)
	}
	wg.Wait()

	if len(spotUpdates) > 0 || len(refreshedTypes) > 0 || len(cursorUpdates) > 0 || len(clearedCursors) > 0 || len(negUpdates) > 0 {
		p.mu.Lock()
		next := p.snapshot.clone()
		if next.currency == "" && detectedCurrency != "" {
			next.currency = detectedCurrency
		}
		for k, v := range spotUpdates {
			if next.currency == "" || strings.EqualFold(v.Currency, next.currency) {
				next.spot[k] = v
			}
		}
		for itName, ts := range refreshedTypes {
			next.spotTypes[itName] = ts
		}
		for itName := range clearedCursors {
			delete(next.spotCursors, itName)
		}
		for itName, cur := range cursorUpdates {
			next.spotCursors[itName] = cur
		}
		for k, expiry := range negUpdates {
			next.negCache[k] = expiry
		}
		pruneExpiredNegCache(next.negCache, p.now())
		p.snapshot = next
		p.mu.Unlock()
		logger.V(1).Info("updated spot pricing snapshot",
			"offeringsUpdated", len(spotUpdates),
			"instanceTypesCompleted", len(refreshedTypes),
			"truncatedCursors", len(cursorUpdates),
			"currency", next.currency)
	}

	if throttled.Load() {
		return ErrThrottled
	}
	return nil
}

type spotRecord struct {
	price     float64
	timestamp time.Time
}

func collectLatestSpotRecords(resp *ecs.DescribeSpotPriceHistoryResponse, expectedInstanceType string, now time.Time, latestByZone map[string]spotRecord) {
	if resp == nil || resp.Body == nil || resp.Body.SpotPrices == nil {
		return
	}
	for _, entry := range resp.Body.SpotPrices.SpotPriceType {
		if entry == nil {
			continue
		}
		itName := tea.StringValue(entry.InstanceType)
		if itName != "" && itName != expectedInstanceType {
			continue
		}
		zoneID := tea.StringValue(entry.ZoneId)
		if zoneID == "" {
			continue
		}
		price := float64(tea.Float32Value(entry.SpotPrice))
		if price <= 0 {
			continue
		}
		ts, err := time.Parse(time.RFC3339, tea.StringValue(entry.Timestamp))
		if err != nil {
			continue
		}
		if now.Sub(ts) > maxSpotRecordAge {
			continue
		}
		if prev, exists := latestByZone[zoneID]; !exists || ts.After(prev.timestamp) {
			latestByZone[zoneID] = spotRecord{price: price, timestamp: ts}
		}
	}
}

// parseOnDemandPrice extracts the hourly compute price from ecs:DescribePrice.
// Because DescribePrice requires a SystemDisk category on 7th/8th-generation families,
// top-level TradePrice includes the 20 GiB system disk; we prefer DetailInfos entry
// with Resource=="instanceType" so on-demand prices are pure compute rates matching spot.
func parseOnDemandPrice(resp *ecs.DescribePriceResponse, now time.Time) (PriceEntry, bool) {
	if resp == nil || resp.Body == nil || resp.Body.PriceInfo == nil || resp.Body.PriceInfo.Price == nil {
		return PriceEntry{}, false
	}
	priceInfo := resp.Body.PriceInfo.Price

	var hourly float64
	if priceInfo.DetailInfos != nil {
		for _, detail := range priceInfo.DetailInfos.DetailInfo {
			if detail == nil {
				continue
			}
			res := strings.TrimSpace(tea.StringValue(detail.Resource))
			if !strings.EqualFold(res, "instanceType") && !strings.EqualFold(res, "instance") {
				continue
			}
			hourly = float64(tea.Float32Value(detail.TradePrice))
			if hourly <= 0 {
				hourly = float64(tea.Float32Value(detail.OriginalPrice))
			}
			if hourly > 0 {
				break
			}
		}
	}
	if hourly <= 0 {
		hourly = float64(tea.Float32Value(priceInfo.TradePrice))
	}
	if hourly <= 0 {
		hourly = float64(tea.Float32Value(priceInfo.OriginalPrice))
	}
	if hourly <= 0 {
		return PriceEntry{}, false
	}

	currency := strings.ToUpper(strings.TrimSpace(tea.StringValue(priceInfo.Currency)))
	if currency == "" {
		currency = "CNY"
	}
	return PriceEntry{
		Hourly:    normalizeHourly(hourly),
		Currency:  currency,
		Source:    SourceECS,
		UpdatedAt: now,
	}, true
}

func isInvalidSystemDiskCategoryError(err error) bool {
	if err == nil {
		return false
	}
	var sdkErr *tea.SDKError
	if stderrors.As(err, &sdkErr) && sdkErr.Code != nil {
		if *sdkErr.Code == errCodeInvalidSystemDiskCategory || *sdkErr.Code == errCodeInstanceTypeNotSupportDiskCat {
			return true
		}
	}
	msg := err.Error()
	return strings.Contains(msg, errCodeInvalidSystemDiskCategory) ||
		strings.Contains(msg, errCodeInstanceTypeNotSupportDiskCat)
}

func filterNegativeCached(instanceTypes []string, capacityType string, negCache map[negCacheKey]time.Time, now time.Time) []string {
	out := make([]string, 0, len(instanceTypes))
	for _, it := range instanceTypes {
		if expiry, exists := negCache[negCacheKey{instanceType: it, capacityType: capacityType}]; exists && now.Before(expiry) {
			continue
		}
		out = append(out, it)
	}
	return out
}

func pruneExpiredNegCache(negCache map[negCacheKey]time.Time, now time.Time) {
	for k, expiry := range negCache {
		if !now.Before(expiry) {
			delete(negCache, k)
		}
	}
}

func uniqueSorted(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		result = append(result, v)
	}
	sort.Strings(result)
	return result
}

func normalizeHourly(value float64) float64 {
	return math.Round(value*1_000_000) / 1_000_000
}

// Currency returns the locked account currency ("CNY", "USD", "JPY", etc.), or "" before the first live fetch.
func (p *Provider) Currency() string {
	if p == nil {
		return ""
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.snapshot.currency
}

// GetPricing returns a snapshot map of currently cached fresh live on-demand prices.
func (p *Provider) GetPricing(_ context.Context) (map[string]float64, error) {
	if p == nil {
		return map[string]float64{}, nil
	}
	now := p.now()
	p.mu.RLock()
	snap := p.snapshot
	p.mu.RUnlock()

	result := make(map[string]float64, len(snap.onDemand))
	for k, entry := range snap.onDemand {
		if entry.Hourly > 0 && now.Sub(entry.UpdatedAt) <= p.onDemandStaleTTL {
			result[k] = entry.Hourly
		}
	}
	return result, nil
}

// GetInstanceTypePrice returns the known live on-demand price for a specific instance type, or 0 if not cached.
func (p *Provider) GetInstanceTypePrice(_ context.Context, instanceType string) (float64, error) {
	price, ok := p.OnDemandPrice(instanceType)
	if !ok {
		return 0, nil
	}
	return price, nil
}

// GetSpotPricing returns a map of currently known spot prices keyed by "instanceType:zoneID".
func (p *Provider) GetSpotPricing(_ context.Context) (map[string]float64, error) {
	if p == nil {
		return map[string]float64{}, nil
	}
	now := p.now()
	p.mu.RLock()
	snap := p.snapshot
	p.mu.RUnlock()

	result := make(map[string]float64, len(snap.spot))
	for k, entry := range snap.spot {
		if entry.Hourly > 0 && now.Sub(entry.UpdatedAt) <= p.spotStaleTTL {
			result[fmt.Sprintf("%s:%s", k.instanceType, k.zoneID)] = entry.Hourly
		}
	}
	return result, nil
}
