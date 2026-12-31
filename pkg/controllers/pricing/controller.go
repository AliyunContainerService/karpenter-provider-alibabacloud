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
	"sort"
	"sync"
	"time"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instancetype"
	providerpricing "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/pricing"
	"github.com/awslabs/operatorpkg/reconciler"
	"github.com/awslabs/operatorpkg/singleton"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	coreapis "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

const (
	defaultSpotRefreshInterval  = 30 * time.Minute
	initialThrottleBackoff      = 2 * time.Minute
	DefaultBatchSize            = 5
	DefaultBatchInterval        = 1 * time.Second
	maxSpotCursorPassesPerCycle = 5
)

type spotCursorChecker interface {
	HasSpotCursor(instanceType string) bool
}

// InstanceTypeLister provides cached instance types and requirement filtering.
type InstanceTypeLister interface {
	List(ctx context.Context) ([]*instancetype.InstanceType, error)
	Filter(ctx context.Context, instanceTypes []*instancetype.InstanceType, requirements []instancetype.InstanceTypeRequirement) []*instancetype.InstanceType
}

// PricingUpdater abstracts pricing.Provider update and freshness checks for testing.
type PricingUpdater interface {
	UpdateOnDemandPricing(ctx context.Context, instanceTypes []string) error
	UpdateSpotPricing(ctx context.Context, instanceTypes []string) error
	NeedsOnDemandRefresh(instanceType string) bool
	NeedsSpotRefresh(instanceType string) bool
}

// Controller periodically refreshes on-demand and spot pricing for only the instance types
// actively referenced by the cluster's NodePools and ECSNodeClasses.
// Pacing is owned explicitly by the controller via fixed-size batches and RequeueAfter
// rather than sleeping inside pricing.Provider.
type Controller struct {
	kubeClient           client.Client
	instanceTypeProvider InstanceTypeLister
	pricingProvider      PricingUpdater
	onDemandInterval     time.Duration
	spotInterval         time.Duration
	batchSize            int
	batchInterval        time.Duration
	now                  func() time.Time

	mu                      sync.Mutex
	lastFullOnDemandRefresh time.Time
	lastFullSpotRefresh     time.Time
	odCycleActive           bool
	odCycleAttempted        map[string]struct{}
	incODAttempted          map[string]struct{}
	spotCycleActive         bool
	spotCycleAttempted      map[string]int
	incSpotAttempted        map[string]int
	throttleStreak          int
}

// NewController constructs a dual-interval pricing refresh controller.
// On-demand prices refresh every onDemandInterval (default 12h); spot prices refresh every
// min(30m, onDemandInterval). Refresh work is paced in small batches (default 5 types / 1s
// via RequeueAfter) so reconcile never blocks on internal rate limiters.
func NewController(
	kubeClient client.Client,
	instanceTypeProvider InstanceTypeLister,
	pricingProvider PricingUpdater,
	onDemandInterval time.Duration,
) *Controller {
	if onDemandInterval <= 0 {
		onDemandInterval = 12 * time.Hour
	}
	spotInterval := defaultSpotRefreshInterval
	if onDemandInterval < spotInterval {
		spotInterval = onDemandInterval
	}
	return &Controller{
		kubeClient:           kubeClient,
		instanceTypeProvider: instanceTypeProvider,
		pricingProvider:      pricingProvider,
		onDemandInterval:     onDemandInterval,
		spotInterval:         spotInterval,
		batchSize:            DefaultBatchSize,
		batchInterval:        DefaultBatchInterval,
		now:                  time.Now,
	}
}

// WithBatching overrides the per-reconcile batch size and inter-batch requeue interval.
func (c *Controller) WithBatching(batchSize int, batchInterval time.Duration) *Controller {
	if batchSize >= 1 {
		c.batchSize = batchSize
	}
	if batchInterval > 0 {
		c.batchInterval = batchInterval
	}
	return c
}

// WithClock overrides the controller clock (intended for tests).
func (c *Controller) WithClock(now func() time.Time) *Controller {
	if now != nil {
		c.now = now
	}
	return c
}

func (c *Controller) hasSpotCursor(instanceType string) bool {
	if checker, ok := c.pricingProvider.(spotCursorChecker); ok {
		return checker.HasSpotCursor(instanceType)
	}
	return false
}

// Reconcile performs scoped dual-interval batched pricing refresh with exponential backoff on throttling.
// Each reconcile processes at most batchSize instance types across on-demand and spot, returning
// RequeueAfter: batchInterval while additional batches remain in the current sweep.
func (c *Controller) Reconcile(ctx context.Context) (reconciler.Result, error) {
	if c.pricingProvider == nil || c.instanceTypeProvider == nil || c.kubeClient == nil {
		return reconciler.Result{RequeueAfter: c.spotInterval}, nil
	}

	logger := log.FromContext(ctx)
	onDemandCandidates, spotCandidates, err := c.collectActiveCandidates(ctx)
	if err != nil {
		logger.Error(err, "failed to collect active pricing candidates")
		return reconciler.Result{RequeueAfter: initialThrottleBackoff}, nil
	}
	if len(onDemandCandidates) == 0 && len(spotCandidates) == 0 {
		c.mu.Lock()
		c.odCycleActive = false
		c.odCycleAttempted = nil
		c.incODAttempted = nil
		c.spotCycleActive = false
		c.spotCycleAttempted = nil
		c.incSpotAttempted = nil
		c.mu.Unlock()
		return reconciler.Result{RequeueAfter: c.spotInterval}, nil
	}

	now := c.now()
	c.mu.Lock()
	if !c.odCycleActive && (c.lastFullOnDemandRefresh.IsZero() || now.Sub(c.lastFullOnDemandRefresh) >= c.onDemandInterval) {
		c.odCycleActive = true
		c.odCycleAttempted = make(map[string]struct{})
		c.incODAttempted = nil
	}
	if !c.spotCycleActive && (c.lastFullSpotRefresh.IsZero() || now.Sub(c.lastFullSpotRefresh) >= c.spotInterval) {
		c.spotCycleActive = true
		c.spotCycleAttempted = make(map[string]int)
		c.incSpotAttempted = nil
	}

	odCycle := c.odCycleActive
	pendingOD := c.selectPendingODLocked(onDemandCandidates)
	if len(pendingOD) == 0 {
		if odCycle {
			c.odCycleActive = false
			c.odCycleAttempted = nil
			c.lastFullOnDemandRefresh = now
		} else {
			c.incODAttempted = nil
		}
	}
	c.mu.Unlock()

	budget := c.batchSize
	if budget <= 0 {
		budget = DefaultBatchSize
	}

	if len(pendingOD) > 0 {
		batchLen := minInt(budget, len(pendingOD))
		odBatch := pendingOD[:batchLen]
		if err := c.pricingProvider.UpdateOnDemandPricing(ctx, odBatch); err != nil {
			if stderrors.Is(err, providerpricing.ErrThrottled) {
				return c.handleThrottle(logger), nil
			}
			logger.Error(err, "on-demand pricing refresh returned error")
		}
		budget -= len(odBatch)

		c.mu.Lock()
		c.throttleStreak = 0
		if c.odCycleActive {
			if c.odCycleAttempted == nil {
				c.odCycleAttempted = make(map[string]struct{})
			}
			for _, it := range odBatch {
				c.odCycleAttempted[it] = struct{}{}
			}
			if len(c.selectPendingODLocked(onDemandCandidates)) > 0 {
				c.mu.Unlock()
				return reconciler.Result{RequeueAfter: c.batchInterval}, nil
			}
			c.odCycleActive = false
			c.odCycleAttempted = nil
			c.lastFullOnDemandRefresh = c.now()
		} else {
			if c.incODAttempted == nil {
				c.incODAttempted = make(map[string]struct{})
			}
			for _, it := range odBatch {
				c.incODAttempted[it] = struct{}{}
			}
			if len(c.selectPendingODLocked(onDemandCandidates)) > 0 {
				c.mu.Unlock()
				return reconciler.Result{RequeueAfter: c.batchInterval}, nil
			}
			c.incODAttempted = nil
		}
		c.mu.Unlock()
	}

	c.mu.Lock()
	spotCycle := c.spotCycleActive
	pendingSpot := c.selectPendingSpotLocked(spotCandidates)
	if len(pendingSpot) == 0 {
		if spotCycle {
			c.spotCycleActive = false
			c.spotCycleAttempted = nil
			c.lastFullSpotRefresh = c.now()
		} else {
			c.incSpotAttempted = nil
		}
	}
	c.mu.Unlock()

	if len(pendingSpot) > 0 {
		if budget <= 0 {
			return reconciler.Result{RequeueAfter: c.batchInterval}, nil
		}
		batchLen := minInt(budget, len(pendingSpot))
		spotBatch := pendingSpot[:batchLen]
		if err := c.pricingProvider.UpdateSpotPricing(ctx, spotBatch); err != nil {
			if stderrors.Is(err, providerpricing.ErrThrottled) {
				return c.handleThrottle(logger), nil
			}
			logger.Error(err, "spot pricing refresh returned error")
		}

		c.mu.Lock()
		c.throttleStreak = 0
		if c.spotCycleActive {
			if c.spotCycleAttempted == nil {
				c.spotCycleAttempted = make(map[string]int)
			}
			for _, it := range spotBatch {
				c.spotCycleAttempted[it]++
			}
			if len(c.selectPendingSpotLocked(spotCandidates)) > 0 {
				c.mu.Unlock()
				return reconciler.Result{RequeueAfter: c.batchInterval}, nil
			}
			c.spotCycleActive = false
			c.spotCycleAttempted = nil
			c.lastFullSpotRefresh = c.now()
		} else {
			if c.incSpotAttempted == nil {
				c.incSpotAttempted = make(map[string]int)
			}
			for _, it := range spotBatch {
				c.incSpotAttempted[it]++
			}
			if len(c.selectPendingSpotLocked(spotCandidates)) > 0 {
				c.mu.Unlock()
				return reconciler.Result{RequeueAfter: c.batchInterval}, nil
			}
			c.incSpotAttempted = nil
		}
		c.mu.Unlock()
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.throttleStreak = 0
	return reconciler.Result{RequeueAfter: c.nextRequeueLocked(c.now())}, nil
}

func (c *Controller) handleThrottle(logger interface{ Info(string, ...any) }) reconciler.Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.throttleStreak++
	backoff := initialThrottleBackoff << (c.throttleStreak - 1)
	if backoff > c.spotInterval || backoff <= 0 {
		backoff = c.spotInterval
	}
	logger.Info("pricing refresh throttled; backing off before retry", "requeueAfter", backoff, "streak", c.throttleStreak)
	return reconciler.Result{RequeueAfter: backoff}
}

func (c *Controller) selectPendingODLocked(candidates []string) []string {
	var pending []string
	if c.odCycleActive {
		for _, it := range candidates {
			if _, done := c.odCycleAttempted[it]; !done {
				pending = append(pending, it)
			}
		}
		return pending
	}
	for _, it := range candidates {
		if _, done := c.incODAttempted[it]; done {
			continue
		}
		if c.pricingProvider.NeedsOnDemandRefresh(it) {
			pending = append(pending, it)
		}
	}
	return pending
}

func (c *Controller) selectPendingSpotLocked(candidates []string) []string {
	var pending []string
	if c.spotCycleActive {
		for _, it := range candidates {
			attempts := c.spotCycleAttempted[it]
			if attempts == 0 || (attempts < maxSpotCursorPassesPerCycle && c.hasSpotCursor(it)) {
				pending = append(pending, it)
			}
		}
		return pending
	}
	for _, it := range candidates {
		attempts := c.incSpotAttempted[it]
		if attempts == 0 {
			if c.pricingProvider.NeedsSpotRefresh(it) {
				pending = append(pending, it)
			}
			continue
		}
		if attempts < maxSpotCursorPassesPerCycle && c.hasSpotCursor(it) {
			pending = append(pending, it)
		}
	}
	return pending
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (c *Controller) nextRequeueLocked(now time.Time) time.Duration {
	next := c.spotInterval
	if !c.lastFullSpotRefresh.IsZero() {
		rem := c.spotInterval - now.Sub(c.lastFullSpotRefresh)
		if rem > 0 && rem < next {
			next = rem
		}
	}
	if !c.lastFullOnDemandRefresh.IsZero() {
		rem := c.onDemandInterval - now.Sub(c.lastFullOnDemandRefresh)
		if rem > 0 && rem < next {
			next = rem
		}
	}
	if next < time.Minute {
		next = time.Minute
	}
	return next
}

// collectActiveCandidates gathers the union of instance types matched by active NodePools
// and their ECSNodeClasses, separating spot-eligible types so on-demand-only clusters make
// zero DescribeSpotPriceHistory calls.
func (c *Controller) collectActiveCandidates(ctx context.Context) ([]string, []string, error) {
	nodePoolList := &coreapis.NodePoolList{}
	if err := c.kubeClient.List(ctx, nodePoolList); err != nil {
		return nil, nil, err
	}
	if len(nodePoolList.Items) == 0 {
		return nil, nil, nil
	}

	nodeClassList := &v1alpha1.ECSNodeClassList{}
	if err := c.kubeClient.List(ctx, nodeClassList); err != nil {
		return nil, nil, err
	}
	nodeClasses := make(map[string]*v1alpha1.ECSNodeClass, len(nodeClassList.Items))
	for i := range nodeClassList.Items {
		nc := &nodeClassList.Items[i]
		nodeClasses[nc.Name] = nc
	}

	allTypes, err := c.instanceTypeProvider.List(ctx)
	if err != nil {
		return nil, nil, err
	}

	odSet := make(map[string]struct{})
	spotSet := make(map[string]struct{})

	for i := range nodePoolList.Items {
		np := &nodePoolList.Items[i]
		if np.Spec.Template.Spec.NodeClassRef == nil {
			continue
		}
		nc, ok := nodeClasses[np.Spec.Template.Spec.NodeClassRef.Name]
		if !ok || len(nc.Status.VSwitches) == 0 {
			continue
		}

		allowedZones := make(map[string]bool, len(nc.Status.VSwitches))
		for _, vs := range nc.Status.VSwitches {
			zoneID := vs.ZoneID
			if zoneID == "" {
				zoneID = vs.Zone
			}
			if zoneID != "" {
				allowedZones[zoneID] = true
			}
		}

		mergedReqs := mergeTemplateRequirements(np.Spec.Template.Labels, np.Spec.Template.Spec.Requirements)
		filtered := c.instanceTypeProvider.Filter(ctx, allTypes, convertRequirements(mergedReqs))
		npAllowsSpot := requirementsAllowCapacityType(mergedReqs, v1alpha1.CapacityTypeSpot)

		for _, it := range filtered {
			if it == nil || it.Name == "" {
				continue
			}
			hasConfiguredZone := false
			supportsSpotInZone := false
			for zoneID, zi := range it.Zones {
				if !allowedZones[zoneID] {
					continue
				}
				hasConfiguredZone = true
				for _, ct := range zi.KnownCapacityTypes {
					if ct == v1alpha1.CapacityTypeSpot {
						supportsSpotInZone = true
						break
					}
				}
			}
			if !hasConfiguredZone {
				continue
			}
			odSet[it.Name] = struct{}{}
			if npAllowsSpot && supportsSpotInZone {
				spotSet[it.Name] = struct{}{}
			}
		}
	}

	return sortedKeys(odSet), sortedKeys(spotSet), nil
}

func mergeTemplateRequirements(labels map[string]string, reqs []coreapis.NodeSelectorRequirementWithMinValues) []coreapis.NodeSelectorRequirementWithMinValues {
	if len(labels) == 0 {
		return reqs
	}
	merged := make([]coreapis.NodeSelectorRequirementWithMinValues, 0, len(reqs)+len(labels))
	merged = append(merged, reqs...)
	for k, v := range labels {
		merged = append(merged, coreapis.NodeSelectorRequirementWithMinValues{
			NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      k,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{v},
			},
		})
	}
	return merged
}

func convertRequirements(reqs []coreapis.NodeSelectorRequirementWithMinValues) []instancetype.InstanceTypeRequirement {
	out := make([]instancetype.InstanceTypeRequirement, 0, len(reqs))
	for _, req := range reqs {
		var op instancetype.InstanceTypeOperator
		switch req.Operator {
		case corev1.NodeSelectorOpIn:
			op = instancetype.InstanceTypeOperatorIn
		case corev1.NodeSelectorOpNotIn:
			op = instancetype.InstanceTypeOperatorNotIn
		case corev1.NodeSelectorOpExists:
			op = instancetype.InstanceTypeOperatorExists
		case corev1.NodeSelectorOpDoesNotExist:
			op = instancetype.InstanceTypeOperatorDoesNotExist
		default:
			continue
		}
		out = append(out, instancetype.InstanceTypeRequirement{
			Key:      req.Key,
			Operator: op,
			Values:   req.Values,
		})
	}
	return out
}

func requirementsAllowCapacityType(reqs []coreapis.NodeSelectorRequirementWithMinValues, capacityType string) bool {
	hasKey := false
	for _, r := range reqs {
		if r.Key == coreapis.CapacityTypeLabelKey {
			hasKey = true
			break
		}
	}
	if !hasKey {
		return capacityType == v1alpha1.CapacityTypeOnDemand
	}
	schedReqs := scheduling.NewNodeSelectorRequirementsWithMinValues(reqs...)
	return schedReqs.Get(coreapis.CapacityTypeLabelKey).Has(capacityType)
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Register registers the pricing refresh controller with the controller-runtime manager.
func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	enqueueSingleton := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
		return []reconcile.Request{{}}
	})
	return builder.ControllerManagedBy(m).
		Named("pricing.refresh").
		WatchesRawSource(singleton.Source()).
		Watches(&coreapis.NodePool{}, enqueueSingleton).
		Complete(singleton.AsReconciler(c))
}
