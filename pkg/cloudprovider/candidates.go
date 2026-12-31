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

package cloudprovider

import (
	"context"
	"fmt"
	"sort"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/cache"
	providererrors "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/errors"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instance"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instancetype"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/pricing"
	ecsutil "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/utils/ecs"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/log"
	coreapis "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

const defaultMaxCreateCandidateAttempts = 20

type launchCandidate struct {
	instanceType *instancetype.InstanceType
	zoneID       string
	capacityType string
	vswitch      v1alpha1.VSwitch
	image        v1alpha1.Image
	price        float64
}

// capacityTypesFromRequirements resolves all allowed capacity types from NodeClaim requirements.
// When karpenter.sh/capacity-type is omitted, defaults to ["on-demand"].
// Strictly respects single-capacity-type restrictions (e.g. spot-only consolidation).
func capacityTypesFromRequirements(reqs []coreapis.NodeSelectorRequirementWithMinValues) []string {
	hasKey := false
	for _, r := range reqs {
		if r.Key == v1alpha1.LabelCapacityType {
			hasKey = true
			break
		}
	}
	if !hasKey {
		return []string{v1alpha1.CapacityTypeOnDemand}
	}

	schedReqs := scheduling.NewNodeSelectorRequirementsWithMinValues(reqs...)
	capReq := schedReqs.Get(coreapis.CapacityTypeLabelKey)
	var allowed []string
	for _, ct := range []string{v1alpha1.CapacityTypeSpot, v1alpha1.CapacityTypeOnDemand} {
		if capReq.Has(ct) {
			allowed = append(allowed, ct)
		}
	}
	return allowed
}

// buildLaunchCandidates expands (instanceType, zone, capacityType, vswitch) launch candidates,
// filtering out combinations known to be unsupported/out-of-stock in ZoneInfo or marked in
// unavailableCache, and orders them deterministically from cheapest to most expensive.
func buildLaunchCandidates(
	instanceTypes []*instancetype.InstanceType,
	vswitches []v1alpha1.VSwitch,
	images []v1alpha1.Image,
	reqs []coreapis.NodeSelectorRequirementWithMinValues,
	pricingProvider *pricing.Provider,
	unavailableCache *cache.UnavailableOfferingsCache,
) []launchCandidate {
	allowedCapTypes := capacityTypesFromRequirements(reqs)
	if len(allowedCapTypes) == 0 || len(instanceTypes) == 0 || len(vswitches) == 0 || len(images) == 0 {
		return nil
	}

	vswitchesByZone := make(map[string][]v1alpha1.VSwitch)
	for _, vs := range vswitches {
		zoneID := vswitchZoneID(vs)
		if zoneID == "" {
			continue
		}
		vswitchesByZone[zoneID] = append(vswitchesByZone[zoneID], vs)
	}

	candidates := make([]launchCandidate, 0, len(instanceTypes)*len(allowedCapTypes))
	for _, it := range instanceTypes {
		if it == nil {
			continue
		}
		img, ok := selectCompatibleImageForArchitecture(images, it.Architecture)
		if !ok {
			continue
		}
		for zoneID, zoneInfo := range it.Zones {
			zoneVSwitches := vswitchesByZone[zoneID]
			if len(zoneVSwitches) == 0 {
				continue
			}
			for _, capType := range allowedCapTypes {
				if !zoneSupportsAvailableCapacityType(zoneInfo, capType) {
					continue
				}
				if unavailableCache != nil && !unavailableCache.IsAvailable(it.Name, zoneID, capType) {
					continue
				}
				price, _ := pricingProvider.ResolvePrice(it, zoneID, capType)
				for _, vsw := range zoneVSwitches {
					if unavailableCache != nil && !unavailableCache.IsVSwitchAvailable(vsw.ID) {
						continue
					}
					candidates = append(candidates, launchCandidate{
						instanceType: it,
						zoneID:       zoneID,
						capacityType: capType,
						vswitch:      vsw,
						image:        img,
						price:        price,
					})
				}
			}
		}
	}

	sortLaunchCandidates(candidates)
	return candidates
}

func sortLaunchCandidates(candidates []launchCandidate) {
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.price != b.price {
			return a.price < b.price
		}
		if ga, gb := gpuCountOf(a.instanceType), gpuCountOf(b.instanceType); ga != gb {
			return ga < gb
		}
		if c := compareQuantity(a.instanceType.CPU, b.instanceType.CPU); c != 0 {
			return c < 0
		}
		if c := compareQuantity(a.instanceType.Memory, b.instanceType.Memory); c != 0 {
			return c < 0
		}
		if a.vswitch.AvailableIPAddressCount != b.vswitch.AvailableIPAddressCount {
			return a.vswitch.AvailableIPAddressCount > b.vswitch.AvailableIPAddressCount
		}
		if a.instanceType.Name != b.instanceType.Name {
			return a.instanceType.Name < b.instanceType.Name
		}
		if a.zoneID != b.zoneID {
			return a.zoneID < b.zoneID
		}
		if a.capacityType != b.capacityType {
			return a.capacityType < b.capacityType
		}
		return a.vswitch.ID < b.vswitch.ID
	})
}

func gpuCountOf(it *instancetype.InstanceType) int64 {
	if it == nil || it.GPU == nil || it.GPU.Count == nil {
		return 0
	}
	return it.GPU.Count.Value()
}

func compareQuantity(a, b *resource.Quantity) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	default:
		return a.Cmp(*b)
	}
}

func zoneSupportsAvailableCapacityType(zi instancetype.ZoneInfo, capacityType string) bool {
	if len(zi.CapacityTypes) > 0 {
		for _, ct := range zi.CapacityTypes {
			if ct == capacityType {
				return true
			}
		}
		return false
	}
	// If KnownCapacityTypes is populated while CapacityTypes is empty, inventory explicitly
	// reported WithoutStock for all capacity types in this zone.
	if len(zi.KnownCapacityTypes) > 0 {
		return false
	}
	// Fallback for minimal ZoneInfo entries that only set Available=true.
	return zi.Available
}

func selectCompatibleImageForArchitecture(images []v1alpha1.Image, targetArch string) (v1alpha1.Image, bool) {
	if len(images) == 0 {
		return v1alpha1.Image{}, false
	}
	if targetArch == "" {
		return images[0], true
	}
	normalizedTarget := ecsutil.KubeArchitecture(targetArch)
	for _, img := range images {
		if ecsutil.KubeArchitecture(img.Architecture) == normalizedTarget {
			return img, true
		}
	}
	return v1alpha1.Image{}, false
}

func vswitchZoneID(vs v1alpha1.VSwitch) string {
	if vs.ZoneID != "" {
		return vs.ZoneID
	}
	return vs.Zone
}

// launchFromCandidates tries sorted launch candidates up to maxAttempts times.
// Capacity failures update unavailableCache and dynamically skip invalidated sibling
// candidates (e.g. other vSwitches in a NoStock zone, or remaining spot candidates on
// region-wide spot unavailability). When all candidates are exhausted due to capacity,
// returns a Karpenter InsufficientCapacityError so the scheduler can pick another zone
// or relax soft constraints.
func launchFromCandidates(
	ctx context.Context,
	candidates []launchCandidate,
	maxAttempts int,
	unavailableCache *cache.UnavailableOfferingsCache,
	buildOpts func(cand launchCandidate) instance.CreateOptions,
	createFn func(context.Context, instance.CreateOptions) (string, error),
) (string, error) {
	if len(candidates) == 0 {
		return "", corecloudprovider.NewInsufficientCapacityError(
			fmt.Errorf("no available launch candidates matching requirements (out of stock or temporarily cached unavailable)"),
		)
	}
	if maxAttempts <= 0 {
		maxAttempts = defaultMaxCreateCandidateAttempts
	}

	logger := log.FromContext(ctx)
	var (
		attempts        int
		lastCapErr      error
		lastIncompatErr error
		localSkipped    = make(map[string]struct{})
	)

	for _, cand := range candidates {
		if attempts >= maxAttempts {
			break
		}
		localKey := cand.instanceType.Name + ":" + cand.zoneID
		if _, skipped := localSkipped[localKey]; skipped {
			continue
		}
		// Skip candidates invalidated by an earlier failure in this same launch loop.
		if unavailableCache != nil {
			if !unavailableCache.IsAvailable(cand.instanceType.Name, cand.zoneID, cand.capacityType) ||
				!unavailableCache.IsVSwitchAvailable(cand.vswitch.ID) {
				continue
			}
		}

		attempts++
		opts := buildOpts(cand)
		instanceID, err := createFn(ctx, opts)
		if err == nil {
			return instanceID, nil
		}

		class := providererrors.ClassifyCreateError(err)
		switch class {
		case providererrors.FailureClassOfferingUnavailable:
			if unavailableCache != nil {
				unavailableCache.MarkUnavailable(cand.instanceType.Name, cand.zoneID, cand.capacityType)
			}
			logger.Info("offering unavailable, trying next candidate",
				"instanceType", cand.instanceType.Name,
				"zone", cand.zoneID,
				"capacityType", cand.capacityType,
				"vswitch", cand.vswitch.ID,
				"error", err)
			lastCapErr = err

		case providererrors.FailureClassOfferingIncompatible:
			// Offering does not support a NodeClass attribute (e.g. systemDisk.category).
			// Skip sibling vSwitches and capacity types for this (instanceType, zone) within
			// this launch without poisoning the shared global unavailableCache for other NodeClasses.
			// Track separately from lastCapErr so an all-incompatible NodePool surfaces the
			// real configuration error instead of InsufficientCapacityError churn.
			localSkipped[localKey] = struct{}{}
			logger.Info("offering incompatible with nodeclass disk/config, trying next candidate",
				"instanceType", cand.instanceType.Name,
				"zone", cand.zoneID,
				"capacityType", cand.capacityType,
				"vswitch", cand.vswitch.ID,
				"error", err)
			lastIncompatErr = err

		case providererrors.FailureClassVSwitchIPExhausted:
			if unavailableCache != nil {
				unavailableCache.MarkVSwitchUnavailable(cand.vswitch.ID)
			}
			logger.Info("vSwitch IP exhausted, trying next candidate",
				"instanceType", cand.instanceType.Name,
				"zone", cand.zoneID,
				"capacityType", cand.capacityType,
				"vswitch", cand.vswitch.ID,
				"error", err)
			lastCapErr = err

		case providererrors.FailureClassZoneCapacityUnavailable:
			if unavailableCache != nil {
				unavailableCache.MarkZoneCapacityTypeUnavailable(cand.zoneID, cand.capacityType)
			}
			logger.Info("zone capacity type unavailable, skipping remaining candidates in zone",
				"zone", cand.zoneID,
				"capacityType", cand.capacityType,
				"error", err)
			lastCapErr = err

		case providererrors.FailureClassCapacityTypeUnavailable:
			if unavailableCache != nil {
				unavailableCache.MarkCapacityTypeUnavailable(cand.capacityType)
			}
			logger.Info("capacity type unavailable, falling back to alternative capacity type if allowed",
				"capacityType", cand.capacityType,
				"error", err)
			lastCapErr = err

		case providererrors.FailureClassTransient:
			// Do not poison unavailableCache and do not return InsufficientCapacityError:
			// let Karpenter's NodeClaim reconciler retry with exponential backoff.
			return "", fmt.Errorf("failed to create instance (transient): %w", err)

		default:
			// Terminal errors (parameter, permission, balance, global instance quota): fail fast.
			return "", fmt.Errorf("failed to create instance: %w", err)
		}
	}

	if lastCapErr != nil {
		return "", corecloudprovider.NewInsufficientCapacityError(
			fmt.Errorf("all launch candidates exhausted (%d attempts across %d candidates), last error: %w", attempts, len(candidates), lastCapErr),
		)
	}
	if lastIncompatErr != nil {
		return "", fmt.Errorf("no compatible offering found for nodeclass configuration (%d attempts across %d candidates), last error: %w", attempts, len(candidates), lastIncompatErr)
	}
	return "", corecloudprovider.NewInsufficientCapacityError(
		fmt.Errorf("all %d launch candidates were skipped as temporarily unavailable", len(candidates)),
	)
}
