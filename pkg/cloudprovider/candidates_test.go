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
	"testing"
	"time"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/cache"
	providererrors "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/errors"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instance"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instancetype"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/pricing"
	ecsutil "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/utils/ecs"
	ecs "github.com/alibabacloud-go/ecs-20140526/v5/client"
	"github.com/alibabacloud-go/tea/tea"
	"github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	coreapis "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

type stubECSClientForIT struct {
	zones *ecs.DescribeZonesResponse
	inv   map[string]*ecs.DescribeAvailableResourceResponse
	types *ecs.DescribeInstanceTypesResponse
}

func (s *stubECSClientForIT) RunInstances(context.Context, *ecs.RunInstancesRequest) (*ecs.RunInstancesResponse, error) {
	panic("unused")
}
func (s *stubECSClientForIT) DescribeInstances(context.Context, *ecs.DescribeInstancesRequest) (*ecs.DescribeInstancesResponse, error) {
	panic("unused")
}
func (s *stubECSClientForIT) DeleteInstances(context.Context, *ecs.DeleteInstancesRequest) (*ecs.DeleteInstancesResponse, error) {
	panic("unused")
}
func (s *stubECSClientForIT) TagResources(context.Context, *ecs.TagResourcesRequest) (*ecs.TagResourcesResponse, error) {
	panic("unused")
}
func (s *stubECSClientForIT) CreateLaunchTemplate(context.Context, *ecs.CreateLaunchTemplateRequest) (*ecs.CreateLaunchTemplateResponse, error) {
	panic("unused")
}
func (s *stubECSClientForIT) DescribeLaunchTemplates(context.Context, *ecs.DescribeLaunchTemplatesRequest) (*ecs.DescribeLaunchTemplatesResponse, error) {
	panic("unused")
}
func (s *stubECSClientForIT) DeleteLaunchTemplate(context.Context, *ecs.DeleteLaunchTemplateRequest) (*ecs.DeleteLaunchTemplateResponse, error) {
	panic("unused")
}
func (s *stubECSClientForIT) DescribeInstanceTypes(context.Context, []string) (*ecs.DescribeInstanceTypesResponse, error) {
	return s.types, nil
}
func (s *stubECSClientForIT) DescribeZones(context.Context) (*ecs.DescribeZonesResponse, error) {
	return s.zones, nil
}
func (s *stubECSClientForIT) DescribeAvailableResource(_ context.Context, req *ecs.DescribeAvailableResourceRequest) (*ecs.DescribeAvailableResourceResponse, error) {
	return s.inv[tea.StringValue(req.SpotStrategy)], nil
}
func (s *stubECSClientForIT) DescribeImages(context.Context, []string, map[string]string) ([]ecs.DescribeImagesResponseBodyImagesImage, error) {
	panic("unused")
}
func (s *stubECSClientForIT) DescribeSecurityGroups(context.Context, string, string, map[string]string) (*ecs.DescribeSecurityGroupsResponse, error) {
	panic("unused")
}
func (s *stubECSClientForIT) DescribeCapacityReservations(context.Context, string, map[string]string) (*ecs.DescribeCapacityReservationsResponse, error) {
	panic("unused")
}
func (s *stubECSClientForIT) DescribePrice(context.Context, *ecs.DescribePriceRequest) (*ecs.DescribePriceResponse, error) {
	panic("unused")
}
func (s *stubECSClientForIT) DescribeSpotPriceHistory(context.Context, *ecs.DescribeSpotPriceHistoryRequest) (*ecs.DescribeSpotPriceHistoryResponse, error) {
	panic("unused")
}

func makeCandidateIT(name, arch, cpu, mem string, gpu int64, zones map[string]instancetype.ZoneInfo) *instancetype.InstanceType {
	it := &instancetype.InstanceType{
		Name:         name,
		Architecture: arch,
		Zones:        zones,
	}
	if cpu != "" {
		q := resource.MustParse(cpu)
		it.CPU = &q
	}
	if mem != "" {
		q := resource.MustParse(mem)
		it.Memory = &q
	}
	if gpu > 0 {
		q := resource.NewQuantity(gpu, resource.DecimalSI)
		it.GPU = &instancetype.GPU{Count: q}
	}
	return it
}

func capReq(values ...string) []coreapis.NodeSelectorRequirementWithMinValues {
	return []coreapis.NodeSelectorRequirementWithMinValues{
		{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
			Key:      v1alpha1.LabelCapacityType,
			Operator: corev1.NodeSelectorOpIn,
			Values:   values,
		}},
	}
}

// TestIssue22_CandidatesOrderedByPriceSmallAndNonGPUFirst replays the exact cn-shanghai
// DescribeInstanceTypes order reported in Issue #22 plus a small GPU type.
func TestIssue22_CandidatesOrderedByPriceSmallAndNonGPUFirst(t *testing.T) {
	z := map[string]instancetype.ZoneInfo{
		"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand"}, KnownCapacityTypes: []string{"on-demand"}},
	}
	input := []*instancetype.InstanceType{
		makeCandidateIT("ecs.r8y.4xlarge", "arm64", "16", "128Gi", 0, z),
		makeCandidateIT("ecs.gn6i-c4g1.xlarge", "amd64", "4", "15Gi", 1, z),
		makeCandidateIT("ecs.g8y.xlarge", "arm64", "4", "16Gi", 0, z),
		makeCandidateIT("ecs.r8y.large", "arm64", "2", "16Gi", 0, z),
		makeCandidateIT("ecs.g8y.large", "arm64", "2", "8Gi", 0, z),
		makeCandidateIT("ecs.c8y.large", "arm64", "2", "4Gi", 0, z),
		makeCandidateIT("ecs.c6r.large", "amd64", "2", "4Gi", 0, z),
	}
	origOrder := lo.Map(input, func(it *instancetype.InstanceType, _ int) string { return it.Name })

	vswitches := []v1alpha1.VSwitch{{ID: "vsw-e", ZoneID: "cn-shanghai-e", AvailableIPAddressCount: 100}}
	images := []v1alpha1.Image{
		{ID: "m-x86", Architecture: "x86_64"},
		{ID: "m-arm", Architecture: "arm64"},
	}
	pricingProv := pricing.NewProvider("cn-shanghai", nil)

	cands := buildLaunchCandidates(input, vswitches, images, capReq("on-demand"), pricingProv, cache.NewUnavailableOfferingsCache())
	require.Len(t, cands, 7)

	gotNames := lo.Map(cands, func(c launchCandidate, _ int) string { return c.instanceType.Name })
	// Smallest / cheapest non-GPU types come first; 16C and GPU come last
	assert.Equal(t, []string{
		"ecs.c6r.large",
		"ecs.c8y.large",
		"ecs.g8y.large",
		"ecs.r8y.large",
		"ecs.g8y.xlarge",
		"ecs.r8y.4xlarge",
		"ecs.gn6i-c4g1.xlarge",
	}, gotNames)

	// Input slice from instancetype cache must never be mutated
	assert.Equal(t, origOrder, lo.Map(input, func(it *instancetype.InstanceType, _ int) string { return it.Name }))
}

// TestIssue25_SpotFallbackToOnDemandWhenBothAllowed verifies both scenarios from Issue #25:
// 1. ZoneInfo reports no spot stock for g6r -> launches on-demand directly without blind spot calls.
// 2. Spot fails at runtime with NoStock -> marks spot unavailable and falls back to on-demand in same Create().
// 3. Spot-only NodeClaim -> NEVER falls back to on-demand and returns InsufficientCapacityError.
func TestIssue25_SpotFallbackToOnDemandWhenBothAllowed(t *testing.T) {
	pricingProv := pricing.NewProvider("cn-shanghai", nil)
	vswitches := []v1alpha1.VSwitch{{ID: "vsw-l", ZoneID: "cn-shanghai-l", AvailableIPAddressCount: 50}}
	images := []v1alpha1.Image{{ID: "m-x86", Architecture: "x86_64"}}

	t.Run("ZoneInfo has only on-demand stock -> skips unsupported spot directly", func(t *testing.T) {
		its := []*instancetype.InstanceType{
			makeCandidateIT("ecs.g6r.xlarge", "amd64", "4", "16Gi", 0, map[string]instancetype.ZoneInfo{
				"cn-shanghai-l": {
					Available:          true,
					CapacityTypes:      []string{"on-demand"},
					KnownCapacityTypes: []string{"on-demand"},
				},
			}),
		}
		cands := buildLaunchCandidates(its, vswitches, images, capReq("on-demand", "spot"), pricingProv, cache.NewUnavailableOfferingsCache())
		require.Len(t, cands, 1)
		assert.Equal(t, "ecs.g6r.xlarge", cands[0].instanceType.Name)
		assert.Equal(t, v1alpha1.CapacityTypeOnDemand, cands[0].capacityType)
	})

	t.Run("Spot fails with NoStock -> falls back to on-demand in same Create()", func(t *testing.T) {
		its := []*instancetype.InstanceType{
			makeCandidateIT("ecs.g6r.xlarge", "amd64", "4", "16Gi", 0, map[string]instancetype.ZoneInfo{
				"cn-shanghai-l": {
					Available:          true,
					CapacityTypes:      []string{"on-demand", "spot"},
					KnownCapacityTypes: []string{"on-demand", "spot"},
				},
			}),
		}
		unavail := cache.NewUnavailableOfferingsCache()
		cands := buildLaunchCandidates(its, vswitches, images, capReq("on-demand", "spot"), pricingProv, unavail)
		require.Len(t, cands, 2)
		assert.Equal(t, v1alpha1.CapacityTypeSpot, cands[0].capacityType)
		assert.Equal(t, v1alpha1.CapacityTypeOnDemand, cands[1].capacityType)

		var tried []string
		id, err := launchFromCandidates(
			context.Background(),
			cands,
			20,
			unavail,
			func(cand launchCandidate) instance.CreateOptions {
				return instance.CreateOptions{
					InstanceType: cand.instanceType.Name,
					VSwitchID:    cand.vswitch.ID,
					SpotStrategy: ecsutil.SpotStrategyForCapacityType(cand.capacityType, nil),
				}
			},
			func(_ context.Context, opts instance.CreateOptions) (string, error) {
				tried = append(tried, opts.SpotStrategy)
				if opts.SpotStrategy != ecsutil.SpotStrategyNoSpot {
					return "", fmt.Errorf("%s: no spot stock", providererrors.ErrCodeNoStock)
				}
				return "i-od-success", nil
			},
		)
		require.NoError(t, err)
		assert.Equal(t, "i-od-success", id)
		assert.Equal(t, []string{ecsutil.SpotStrategyAsPriceGo, ecsutil.SpotStrategyNoSpot}, tried)
		assert.False(t, unavail.IsAvailable("ecs.g6r.xlarge", "cn-shanghai-l", v1alpha1.CapacityTypeSpot))
		assert.True(t, unavail.IsAvailable("ecs.g6r.xlarge", "cn-shanghai-l", v1alpha1.CapacityTypeOnDemand))
	})

	t.Run("Price ordering prevents expensive 16C spot from beating cheap 2C on-demand", func(t *testing.T) {
		z := map[string]instancetype.ZoneInfo{
			"cn-shanghai-l": {
				Available:          true,
				CapacityTypes:      []string{"on-demand", "spot"},
				KnownCapacityTypes: []string{"on-demand", "spot"},
			},
		}
		its := []*instancetype.InstanceType{
			makeCandidateIT("ecs.c6r.large", "amd64", "2", "4Gi", 0, z),
			makeCandidateIT("ecs.r8i.4xlarge", "amd64", "16", "128Gi", 0, z),
		}
		cands := buildLaunchCandidates(its, vswitches, images, capReq("on-demand", "spot"), pricingProv, cache.NewUnavailableOfferingsCache())
		require.Len(t, cands, 4)
		// 2C spot (~0.115) -> 2C on-demand (~0.230) -> 16C spot (~2.160) -> 16C on-demand (~4.320)
		assert.Equal(t, "ecs.c6r.large", cands[0].instanceType.Name)
		assert.Equal(t, v1alpha1.CapacityTypeSpot, cands[0].capacityType)
		assert.Equal(t, "ecs.c6r.large", cands[1].instanceType.Name)
		assert.Equal(t, v1alpha1.CapacityTypeOnDemand, cands[1].capacityType)
		assert.Equal(t, "ecs.r8i.4xlarge", cands[2].instanceType.Name)
		assert.Equal(t, v1alpha1.CapacityTypeSpot, cands[2].capacityType)
	})

	t.Run("Spot-only requirement never falls back to on-demand", func(t *testing.T) {
		its := []*instancetype.InstanceType{
			makeCandidateIT("ecs.g6r.xlarge", "amd64", "4", "16Gi", 0, map[string]instancetype.ZoneInfo{
				"cn-shanghai-l": {
					Available:          true,
					CapacityTypes:      []string{"on-demand", "spot"},
					KnownCapacityTypes: []string{"on-demand", "spot"},
				},
			}),
		}
		unavail := cache.NewUnavailableOfferingsCache()
		cands := buildLaunchCandidates(its, vswitches, images, capReq("spot"), pricingProv, unavail)
		require.Len(t, cands, 1)
		assert.Equal(t, v1alpha1.CapacityTypeSpot, cands[0].capacityType)

		_, err := launchFromCandidates(
			context.Background(),
			cands,
			20,
			unavail,
			func(cand launchCandidate) instance.CreateOptions {
				return instance.CreateOptions{InstanceType: cand.instanceType.Name}
			},
			func(_ context.Context, _ instance.CreateOptions) (string, error) {
				return "", fmt.Errorf("%s", providererrors.ErrCodeNoStock)
			},
		)
		require.Error(t, err)
		assert.True(t, corecloudprovider.IsInsufficientCapacityError(err))
	})
}

// TestIssue26_NoStockMarksUnavailableReturnsICEAndPreservesDriftContract replays Issue #26:
// - All 3 spot types in cn-shanghai-e fail with NoStock -> marked unavailable, ICE returned.
// - NoStock skips sibling vSwitches in same zone; IpNotEnough tries sibling vSwitch.
// - Throttling and Forbidden.RAM do NOT poison cache and do NOT return ICE.
func TestIssue26_NoStockMarksUnavailableReturnsICEAndPreservesDriftContract(t *testing.T) {
	pricingProv := pricing.NewProvider("cn-shanghai", nil)
	images := []v1alpha1.Image{{ID: "m-arm", Architecture: "arm64"}}

	t.Run("NoStock marks offering unavailable, skips sibling vSwitch, and returns ICE", func(t *testing.T) {
		z := map[string]instancetype.ZoneInfo{
			"cn-shanghai-e": {Available: true, CapacityTypes: []string{"spot"}, KnownCapacityTypes: []string{"spot"}},
		}
		its := []*instancetype.InstanceType{
			makeCandidateIT("ecs.r8y.large", "arm64", "2", "16Gi", 0, z),
			makeCandidateIT("ecs.g8y.xlarge", "arm64", "4", "16Gi", 0, z),
			makeCandidateIT("ecs.r8y.xlarge", "arm64", "4", "32Gi", 0, z),
		}
		// Two vSwitches in the same zone cn-shanghai-e
		vswitches := []v1alpha1.VSwitch{
			{ID: "vsw-e1", ZoneID: "cn-shanghai-e", AvailableIPAddressCount: 80},
			{ID: "vsw-e2", ZoneID: "cn-shanghai-e", AvailableIPAddressCount: 40},
		}
		unavail := cache.NewUnavailableOfferingsCache()
		cands := buildLaunchCandidates(its, vswitches, images, capReq("spot"), pricingProv, unavail)
		require.Len(t, cands, 6)

		calls := 0
		_, err := launchFromCandidates(
			context.Background(),
			cands,
			20,
			unavail,
			func(cand launchCandidate) instance.CreateOptions {
				return instance.CreateOptions{InstanceType: cand.instanceType.Name, VSwitchID: cand.vswitch.ID}
			},
			func(_ context.Context, _ instance.CreateOptions) (string, error) {
				calls++
				return "", fmt.Errorf("%s", providererrors.ErrCodeNoStock)
			},
		)
		require.Error(t, err)
		assert.True(t, corecloudprovider.IsInsufficientCapacityError(err), "must return InsufficientCapacityError")
		// Only 3 calls (not 6!), because NoStock on vsw-e1 marks the offering unavailable and skips vsw-e2
		assert.Equal(t, 3, calls)
		assert.False(t, unavail.IsAvailable("ecs.r8y.large", "cn-shanghai-e", "spot"))
		assert.False(t, unavail.IsAvailable("ecs.g8y.xlarge", "cn-shanghai-e", "spot"))
		assert.False(t, unavail.IsAvailable("ecs.r8y.xlarge", "cn-shanghai-e", "spot"))

		// Subsequent buildLaunchCandidates produces 0 candidates -> immediate ICE without any ECS call
		candsNext := buildLaunchCandidates(its, vswitches, images, capReq("spot"), pricingProv, unavail)
		assert.Empty(t, candsNext)
		_, errNext := launchFromCandidates(context.Background(), candsNext, 20, unavail, nil, nil)
		assert.True(t, corecloudprovider.IsInsufficientCapacityError(errNext))
	})

	t.Run("VSwitch IP exhaustion only blocks failing vSwitch and succeeds on sibling vSwitch", func(t *testing.T) {
		z := map[string]instancetype.ZoneInfo{
			"cn-shanghai-e": {Available: true, CapacityTypes: []string{"spot"}, KnownCapacityTypes: []string{"spot"}},
		}
		its := []*instancetype.InstanceType{makeCandidateIT("ecs.g8y.large", "arm64", "2", "8Gi", 0, z)}
		vswitches := []v1alpha1.VSwitch{
			{ID: "vsw-e1", ZoneID: "cn-shanghai-e", AvailableIPAddressCount: 100},
			{ID: "vsw-e2", ZoneID: "cn-shanghai-e", AvailableIPAddressCount: 50},
		}
		unavail := cache.NewUnavailableOfferingsCache()
		cands := buildLaunchCandidates(its, vswitches, images, capReq("spot"), pricingProv, unavail)

		id, err := launchFromCandidates(
			context.Background(),
			cands,
			20,
			unavail,
			func(cand launchCandidate) instance.CreateOptions {
				return instance.CreateOptions{InstanceType: cand.instanceType.Name, VSwitchID: cand.vswitch.ID}
			},
			func(_ context.Context, opts instance.CreateOptions) (string, error) {
				if opts.VSwitchID == "vsw-e1" {
					return "", fmt.Errorf("%s", providererrors.ErrCodeVSwitchIPNotEnough)
				}
				return "i-vsw2-ok", nil
			},
		)
		require.NoError(t, err)
		assert.Equal(t, "i-vsw2-ok", id)
		assert.False(t, unavail.IsVSwitchAvailable("vsw-e1"))
		assert.True(t, unavail.IsVSwitchAvailable("vsw-e2"))
		assert.True(t, unavail.IsAvailable("ecs.g8y.large", "cn-shanghai-e", "spot"))
	})

	t.Run("Throttling and Forbidden.RAM fail fast without poisoning cache or returning ICE", func(t *testing.T) {
		z := map[string]instancetype.ZoneInfo{
			"cn-shanghai-e": {Available: true, CapacityTypes: []string{"spot"}, KnownCapacityTypes: []string{"spot"}},
		}
		its := []*instancetype.InstanceType{
			makeCandidateIT("ecs.g8y.large", "arm64", "2", "8Gi", 0, z),
			makeCandidateIT("ecs.g8y.xlarge", "arm64", "4", "16Gi", 0, z),
		}
		vswitches := []v1alpha1.VSwitch{{ID: "vsw-e1", ZoneID: "cn-shanghai-e"}}

		for _, code := range []string{providererrors.ErrCodeThrottlingUser, providererrors.ErrCodeForbiddenRAM} {
			unavail := cache.NewUnavailableOfferingsCache()
			cands := buildLaunchCandidates(its, vswitches, images, capReq("spot"), pricingProv, unavail)
			calls := 0
			_, err := launchFromCandidates(
				context.Background(),
				cands,
				20,
				unavail,
				func(cand launchCandidate) instance.CreateOptions {
					return instance.CreateOptions{InstanceType: cand.instanceType.Name}
				},
				func(_ context.Context, _ instance.CreateOptions) (string, error) {
					calls++
					return "", fmt.Errorf("%s", code)
				},
			)
			require.Error(t, err)
			assert.Equal(t, 1, calls, "code=%s must fail fast", code)
			assert.False(t, corecloudprovider.IsInsufficientCapacityError(err), "code=%s must not return ICE", code)
			assert.Equal(t, 0, unavail.Count(), "code=%s must not poison unavailable cache", code)
		}
	})

	t.Run("maxAttempts bounds total RunInstances calls", func(t *testing.T) {
		z := map[string]instancetype.ZoneInfo{
			"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand"}, KnownCapacityTypes: []string{"on-demand"}},
		}
		its := []*instancetype.InstanceType{
			makeCandidateIT("ecs.c8y.large", "arm64", "2", "4Gi", 0, z),
			makeCandidateIT("ecs.g8y.large", "arm64", "2", "8Gi", 0, z),
			makeCandidateIT("ecs.r8y.large", "arm64", "2", "16Gi", 0, z),
			makeCandidateIT("ecs.g8y.xlarge", "arm64", "4", "16Gi", 0, z),
		}
		vswitches := []v1alpha1.VSwitch{{ID: "vsw-e1", ZoneID: "cn-shanghai-e"}}
		unavail := cache.NewUnavailableOfferingsCache()
		cands := buildLaunchCandidates(its, vswitches, images, capReq("on-demand"), pricingProv, unavail)

		calls := 0
		_, err := launchFromCandidates(
			context.Background(),
			cands,
			2,
			unavail,
			func(cand launchCandidate) instance.CreateOptions {
				return instance.CreateOptions{InstanceType: cand.instanceType.Name}
			},
			func(_ context.Context, _ instance.CreateOptions) (string, error) {
				calls++
				return "", fmt.Errorf("%s", providererrors.ErrCodeNoStock)
			},
		)
		require.Error(t, err)
		assert.True(t, corecloudprovider.IsInsufficientCapacityError(err))
		assert.Equal(t, 2, calls)
	})

	t.Run("InvalidSystemDiskCategory falls back to compatible type without poisoning global cache", func(t *testing.T) {
		z := map[string]instancetype.ZoneInfo{
			"cn-beijing-j": {
				Available:          true,
				CapacityTypes:      []string{"on-demand", "spot"},
				KnownCapacityTypes: []string{"on-demand", "spot"},
			},
		}
		its := []*instancetype.InstanceType{
			makeCandidateIT("ecs.u1-c1m1.large", "amd64", "2", "2Gi", 0, z),
			makeCandidateIT("ecs.ic5.large", "amd64", "2", "4Gi", 0, z),
		}
		vswitches := []v1alpha1.VSwitch{
			{ID: "vsw-j1", ZoneID: "cn-beijing-j", AvailableIPAddressCount: 100},
			{ID: "vsw-j2", ZoneID: "cn-beijing-j", AvailableIPAddressCount: 50},
		}
		imgs := []v1alpha1.Image{{ID: "m-x86", Architecture: "x86_64"}}
		unavail := cache.NewUnavailableOfferingsCache()
		cands := buildLaunchCandidates(its, vswitches, imgs, capReq("on-demand", "spot"), pricingProv, unavail)
		require.Len(t, cands, 8)
		assert.Equal(t, "ecs.u1-c1m1.large", cands[0].instanceType.Name)

		var tried []string
		id, err := launchFromCandidates(
			context.Background(),
			cands,
			20,
			unavail,
			func(cand launchCandidate) instance.CreateOptions {
				return instance.CreateOptions{
					InstanceType: cand.instanceType.Name,
					VSwitchID:    cand.vswitch.ID,
					SpotStrategy: ecsutil.SpotStrategyForCapacityType(cand.capacityType, nil),
				}
			},
			func(_ context.Context, opts instance.CreateOptions) (string, error) {
				tried = append(tried, opts.InstanceType+"/"+opts.VSwitchID+"/"+opts.SpotStrategy)
				if opts.InstanceType == "ecs.u1-c1m1.large" {
					return "", fmt.Errorf("SDKError: %s", providererrors.ErrCodeInvalidSystemDiskCategory)
				}
				return "i-ic5-ok", nil
			},
		)
		require.NoError(t, err)
		assert.Equal(t, "i-ic5-ok", id)
		// ecs.u1-c1m1.large is tried only once (spot/vsw-j1); its sibling vSwitch (vsw-j2)
		// and other capacityType (on-demand) in cn-beijing-j are skipped locally.
		assert.Equal(t, []string{
			"ecs.u1-c1m1.large/vsw-j1/" + ecsutil.SpotStrategyAsPriceGo,
			"ecs.ic5.large/vsw-j1/" + ecsutil.SpotStrategyAsPriceGo,
		}, tried)
		assert.Equal(t, 0, unavail.Count(), "disk incompatibility must not poison cross-NodeClass global unavailable cache")
		assert.True(t, unavail.IsAvailable("ecs.u1-c1m1.large", "cn-beijing-j", "spot"))
		assert.True(t, unavail.IsAvailable("ecs.u1-c1m1.large", "cn-beijing-j", "on-demand"))
	})

	t.Run("All-incompatible offerings return non-ICE configuration error without poisoning cache", func(t *testing.T) {
		z := map[string]instancetype.ZoneInfo{
			"cn-beijing-j": {
				Available:          true,
				CapacityTypes:      []string{"on-demand", "spot"},
				KnownCapacityTypes: []string{"on-demand", "spot"},
			},
		}
		its := []*instancetype.InstanceType{
			makeCandidateIT("ecs.u1-c1m1.large", "amd64", "2", "2Gi", 0, z),
			makeCandidateIT("ecs.g7.large", "amd64", "2", "8Gi", 0, z),
		}
		vswitches := []v1alpha1.VSwitch{
			{ID: "vsw-j1", ZoneID: "cn-beijing-j", AvailableIPAddressCount: 100},
			{ID: "vsw-j2", ZoneID: "cn-beijing-j", AvailableIPAddressCount: 50},
		}
		imgs := []v1alpha1.Image{{ID: "m-x86", Architecture: "x86_64"}}
		unavail := cache.NewUnavailableOfferingsCache()
		cands := buildLaunchCandidates(its, vswitches, imgs, capReq("on-demand", "spot"), pricingProv, unavail)

		calls := 0
		_, err := launchFromCandidates(
			context.Background(),
			cands,
			20,
			unavail,
			func(cand launchCandidate) instance.CreateOptions {
				return instance.CreateOptions{
					InstanceType: cand.instanceType.Name,
					VSwitchID:    cand.vswitch.ID,
				}
			},
			func(_ context.Context, _ instance.CreateOptions) (string, error) {
				calls++
				return "", fmt.Errorf("SDKError: %s", providererrors.ErrCodeInvalidSystemDiskCategory)
			},
		)
		require.Error(t, err)
		assert.Equal(t, 2, calls, "each incompatible (instanceType, zone) should only be tried once")
		assert.False(t, corecloudprovider.IsInsufficientCapacityError(err), "pure disk/config incompatibility must NOT be wrapped as InsufficientCapacityError")
		assert.Contains(t, err.Error(), providererrors.ErrCodeInvalidSystemDiskCategory)
		assert.Equal(t, 0, unavail.Count(), "disk incompatibility must not poison global unavailable cache")
	})
}

// TestGetInstanceTypesPricingConsolidationAndUnavailableDriftSafety verifies end-to-end
// CloudProvider.GetInstanceTypes() behavior with pricingProvider + UnavailableOfferingsCache:
// - Positive prices enabling Karpenter core OrderByPrice and Consolidation.
// - Cached unavailable offerings become Available=false while remaining in Offerings (drift safe).
func TestGetInstanceTypesPricingConsolidationAndUnavailableDriftSafety(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	nodeClass := &v1alpha1.ECSNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       v1alpha1.ECSNodeClassSpec{ClusterID: "c-test"},
		Status: v1alpha1.ECSNodeClassStatus{
			VSwitches: []v1alpha1.VSwitch{
				{ID: "vsw-e1", ZoneID: "cn-shanghai-e"},
				{ID: "vsw-l1", ZoneID: "cn-shanghai-l"},
			},
		},
	}
	nodeClass.StatusConditions().SetTrue(status.ConditionReady)
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nodeClass).Build()

	mkInv := func() *ecs.DescribeAvailableResourceResponse {
		supported := []*ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResourcesAvailableResourceSupportedResourcesSupportedResource{
			{Value: tea.String("ecs.c8y.large"), StatusCategory: tea.String("WithStock")},
			{Value: tea.String("ecs.r8y.4xlarge"), StatusCategory: tea.String("WithStock")},
		}
		mkZone := func(z string) *ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZone {
			return &ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZone{
				ZoneId: tea.String(z),
				AvailableResources: &ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResources{
					AvailableResource: []*ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResourcesAvailableResource{
						{
							Type: tea.String("InstanceType"),
							SupportedResources: &ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResourcesAvailableResourceSupportedResources{
								SupportedResource: supported,
							},
						},
					},
				},
			}
		}
		return &ecs.DescribeAvailableResourceResponse{
			Body: &ecs.DescribeAvailableResourceResponseBody{
				AvailableZones: &ecs.DescribeAvailableResourceResponseBodyAvailableZones{
					AvailableZone: []*ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZone{
						mkZone("cn-shanghai-e"),
						mkZone("cn-shanghai-l"),
					},
				},
			},
		}
	}

	stubECS := &stubECSClientForIT{
		zones: &ecs.DescribeZonesResponse{
			Body: &ecs.DescribeZonesResponseBody{
				Zones: &ecs.DescribeZonesResponseBodyZones{
					Zone: []*ecs.DescribeZonesResponseBodyZonesZone{
						{ZoneId: tea.String("cn-shanghai-e")},
						{ZoneId: tea.String("cn-shanghai-l")},
					},
				},
			},
		},
		inv: map[string]*ecs.DescribeAvailableResourceResponse{
			ecsutil.SpotStrategyNoSpot:    mkInv(),
			ecsutil.SpotStrategyAsPriceGo: mkInv(),
		},
		types: &ecs.DescribeInstanceTypesResponse{
			Body: &ecs.DescribeInstanceTypesResponseBody{
				InstanceTypes: &ecs.DescribeInstanceTypesResponseBodyInstanceTypes{
					InstanceType: []*ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
						{
							InstanceTypeId:  tea.String("ecs.r8y.4xlarge"),
							CpuCoreCount:    tea.Int32(16),
							MemorySize:      tea.Float32(128),
							CpuArchitecture: tea.String("ARM64"),
						},
						{
							InstanceTypeId:  tea.String("ecs.c8y.large"),
							CpuCoreCount:    tea.Int32(2),
							MemorySize:      tea.Float32(4),
							CpuArchitecture: tea.String("ARM64"),
						},
					},
				},
			},
		},
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	unavail := cache.NewUnavailableOfferingsCacheWithTTL(5 * time.Minute).WithClock(func() time.Time { return now })
	pricingProv := pricing.NewProvider("cn-shanghai", nil, pricing.WithClock(func() time.Time { return now }))
	itProvider := instancetype.NewProvider("cn-shanghai", stubECS)

	cp := &CloudProvider{
		kubeClient:           kubeClient,
		instanceTypeProvider: itProvider,
		pricingProvider:      pricingProv,
		unavailableOfferings: unavail,
	}

	nodePool := &coreapis.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: coreapis.NodePoolSpec{
			Template: coreapis.NodeClaimTemplate{
				Spec: coreapis.NodeClaimTemplateSpec{
					NodeClassRef: &coreapis.NodeClassReference{Name: "default"},
				},
			},
		},
	}

	// Mark (ecs.c8y.large, cn-shanghai-e, spot) unavailable via runtime cache
	unavail.MarkUnavailable("ecs.c8y.large", "cn-shanghai-e", "spot")

	coreITs, err := cp.GetInstanceTypes(context.Background(), nodePool)
	require.NoError(t, err)
	require.Len(t, coreITs, 2)

	byName := lo.SliceToMap(coreITs, func(it *corecloudprovider.InstanceType) (string, *corecloudprovider.InstanceType) {
		return it.Name, it
	})
	small := byName["ecs.c8y.large"]
	big := byName["ecs.r8y.4xlarge"]
	require.NotNil(t, small)
	require.NotNil(t, big)

	// 1. Consolidation & OrderByPrice: small node cheapest price < big node cheapest price, both > 0
	smallCheapest := small.Offerings.Available().Cheapest()
	bigCheapest := big.Offerings.Available().Cheapest()
	require.NotNil(t, smallCheapest)
	require.NotNil(t, bigCheapest)
	assert.Greater(t, smallCheapest.Price, 0.0)
	assert.Less(t, smallCheapest.Price, bigCheapest.Price)

	ordered := corecloudprovider.InstanceTypes(coreITs).OrderByPrice(scheduling.NewRequirements())
	assert.Equal(t, "ecs.c8y.large", ordered[0].Name)

	// 2. Drift safety: unavailable (cn-shanghai-e, spot) offering is still compatible for HasCompatible()
	//    but excluded from Offerings.Available() for scheduling!
	nodeLabels := scheduling.NewLabelRequirements(map[string]string{
		corev1.LabelTopologyZone:      "cn-shanghai-e",
		coreapis.CapacityTypeLabelKey: "spot",
	})
	assert.True(t, small.Offerings.HasCompatible(nodeLabels), "drift controller must still see unavailable offering")
	assert.False(t, small.Offerings.Available().HasCompatible(nodeLabels), "scheduler must not schedule on unavailable offering")

	// 3. When all vSwitches in cn-shanghai-l are IP-exhausted, cn-shanghai-l becomes Available=false
	unavail.MarkVSwitchUnavailable("vsw-l1")
	coreITsAfterIP, err := cp.GetInstanceTypes(context.Background(), nodePool)
	require.NoError(t, err)
	smallAfterIP := lo.SliceToMap(coreITsAfterIP, func(it *corecloudprovider.InstanceType) (string, *corecloudprovider.InstanceType) {
		return it.Name, it
	})["ecs.c8y.large"]
	zoneLLabels := scheduling.NewLabelRequirements(map[string]string{
		corev1.LabelTopologyZone:      "cn-shanghai-l",
		coreapis.CapacityTypeLabelKey: "on-demand",
	})
	assert.True(t, smallAfterIP.Offerings.HasCompatible(zoneLLabels))
	assert.False(t, smallAfterIP.Offerings.Available().HasCompatible(zoneLLabels))
}
