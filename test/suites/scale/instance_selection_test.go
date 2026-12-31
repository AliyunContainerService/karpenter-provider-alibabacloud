//go:build integration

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

package scale

import (
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instancetype"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/pricing"
	ecsutil "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/utils/ecs"
	environmentcs "github.com/AliyunContainerService/karpenter-provider-alibabacloud/test/pkg/cs"
	ecs "github.com/alibabacloud-go/ecs-20140526/v5/client"
	"github.com/alibabacloud-go/tea/tea"
	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	coretest "sigs.k8s.io/karpenter/pkg/test"
)

const instanceSelectionPauseImage = "registry-cn-hangzhou.ack.aliyuncs.com/acs/pause:3.9"

type discoveredSpec struct {
	Name      string
	CPU       int32
	MemoryGiB float32
	GPU       int32
	Arch      string
}

type liveStockMap map[string]map[string]map[string]bool // instanceType -> zone -> capacityType -> hasStock

var _ = Describe("InstanceSelection", Label("instance-selection"), func() {
	// setupNodeClass creates the ECSNodeClass, waits for Ready=True, and returns its resolved zones.
	setupNodeClass := func(suffix string) []string {
		nodeClass.Name = "scale-sel-" + suffix
		nodeClass.Spec.Tags = env.TestTags("sel-" + suffix)
		env.ExpectCreated(nodeClass)

		var zones []string
		Eventually(func(g Gomega) {
			nc := &v1alpha1.ECSNodeClass{}
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(nodeClass), nc)).To(Succeed())
			g.Expect(nc.StatusConditions().IsTrue(status.ConditionReady)).To(BeTrue(), "expected ECSNodeClass to become Ready")
			g.Expect(nc.Status.VSwitches).NotTo(BeEmpty(), "expected resolved VSwitches on ECSNodeClass")

			seen := map[string]struct{}{}
			zones = nil
			for _, vs := range nc.Status.VSwitches {
				z := vs.ZoneID
				if z == "" {
					z = vs.Zone
				}
				if z != "" {
					if _, ok := seen[z]; !ok {
						seen[z] = struct{}{}
						zones = append(zones, z)
					}
				}
			}
			sort.Strings(zones)
			g.Expect(zones).NotTo(BeEmpty())
		}).WithTimeout(3 * time.Minute).WithPolling(3 * time.Second).Should(Succeed())
		return zones
	}

	configureSelectionPool := func(suffix string, capacityTypes, instanceTypes []string) {
		nodePool.Name = "scale-sel-pool-" + suffix
		nodePool.Spec.Template.Spec.NodeClassRef = &karpv1.NodeClassReference{
			Group: "karpenter.alibabacloud.com",
			Kind:  "ECSNodeClass",
			Name:  nodeClass.Name,
		}
		nodePool.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{
				NodeSelectorRequirement: corev1.NodeSelectorRequirement{
					Key:      v1alpha1.LabelCapacityType,
					Operator: corev1.NodeSelectorOpIn,
					Values:   capacityTypes,
				},
			},
			{
				NodeSelectorRequirement: corev1.NodeSelectorRequirement{
					Key:      corev1.LabelInstanceTypeStable,
					Operator: corev1.NodeSelectorOpIn,
					Values:   instanceTypes,
				},
			},
		}
	}

	queryLiveStock := func(zones []string) liveStockMap {
		zoneSet := lo.SliceToMap(zones, func(z string) (string, bool) { return z, true })
		stock := liveStockMap{}
		queries := []struct {
			spotStrategy string
			capacityType string
		}{
			{ecsutil.SpotStrategyNoSpot, v1alpha1.CapacityTypeOnDemand},
			{ecsutil.SpotStrategyAsPriceGo, v1alpha1.CapacityTypeSpot},
		}
		for _, q := range queries {
			resp, err := env.ECSAPI.DescribeAvailableResource(env.Context, &ecs.DescribeAvailableResourceRequest{
				RegionId:            tea.String(env.Region),
				DestinationResource: tea.String("InstanceType"),
				InstanceChargeType:  tea.String(ecsutil.ChargeTypePostPaid),
				SpotStrategy:        tea.String(q.spotStrategy),
			})
			Expect(err).NotTo(HaveOccurred(), "DescribeAvailableResource failed for %s", q.capacityType)
			if resp == nil || resp.Body == nil || resp.Body.AvailableZones == nil {
				continue
			}
			for _, az := range resp.Body.AvailableZones.AvailableZone {
				if az == nil || az.ZoneId == nil || !zoneSet[*az.ZoneId] || az.AvailableResources == nil {
					continue
				}
				zoneID := *az.ZoneId
				for _, ar := range az.AvailableResources.AvailableResource {
					if ar == nil || ar.Type == nil || *ar.Type != "InstanceType" || ar.SupportedResources == nil {
						continue
					}
					for _, sr := range ar.SupportedResources.SupportedResource {
						if sr == nil || sr.Value == nil || sr.StatusCategory == nil {
							continue
						}
						hasStock := *sr.StatusCategory == "WithStock" || *sr.StatusCategory == "ClosedWithStock"
						itID := *sr.Value
						if stock[itID] == nil {
							stock[itID] = map[string]map[string]bool{}
						}
						if stock[itID][zoneID] == nil {
							stock[itID][zoneID] = map[string]bool{}
						}
						if prev, seen := stock[itID][zoneID][q.capacityType]; !seen || (!prev && hasStock) {
							stock[itID][zoneID][q.capacityType] = hasStock
						}
					}
				}
			}
		}
		return stock
	}

	hasStockInAnyZone := func(stock liveStockMap, itName string, zones []string, capType string) bool {
		for _, z := range zones {
			if stock[itName][z][capType] {
				return true
			}
		}
		return false
	}

	queryAllECSInstanceSpecs := func() map[string]discoveredSpec {
		resp, err := env.ECSAPI.DescribeInstanceTypes(env.Context, nil)
		Expect(err).NotTo(HaveOccurred(), "DescribeInstanceTypes failed")
		specs := map[string]discoveredSpec{}
		if resp == nil || resp.Body == nil || resp.Body.InstanceTypes == nil {
			return specs
		}
		for _, it := range resp.Body.InstanceTypes.InstanceType {
			if it == nil || it.InstanceTypeId == nil || it.CpuCoreCount == nil || it.MemorySize == nil {
				continue
			}
			arch := v1alpha1.ArchitectureAmd64
			if it.CpuArchitecture != nil {
				arch = ecsutil.KubeArchitecture(*it.CpuArchitecture)
			}
			var gpu int32
			if it.GPUAmount != nil {
				gpu = *it.GPUAmount
			}
			specs[*it.InstanceTypeId] = discoveredSpec{
				Name:      *it.InstanceTypeId,
				CPU:       *it.CpuCoreCount,
				MemoryGiB: *it.MemorySize,
				GPU:       gpu,
				Arch:      arch,
			}
		}
		return specs
	}

	resolveReferencePrice := func(spec discoveredSpec, zones []string, capType string) float64 {
		p := pricing.NewProvider(env.Region, env.ECSAPI)
		if capType == v1alpha1.CapacityTypeSpot {
			_ = p.UpdateSpotPricing(env.Context, []string{spec.Name})
		} else {
			_ = p.UpdateOnDemandPricing(env.Context, []string{spec.Name})
		}
		cpuQ := resource.NewQuantity(int64(spec.CPU), resource.DecimalSI)
		memQ := resource.NewQuantity(int64(float64(spec.MemoryGiB)*1024*1024*1024), resource.BinarySI)
		it := &instancetype.InstanceType{
			Name:         spec.Name,
			Architecture: spec.Arch,
			CPU:          cpuQ,
			Memory:       memQ,
		}
		if spec.GPU > 0 {
			gpuQ := resource.NewQuantity(int64(spec.GPU), resource.DecimalSI)
			it.GPU = &instancetype.GPU{Count: gpuQ}
		}
		best := math.MaxFloat64
		for _, z := range zones {
			price, _ := p.ResolvePrice(it, z, capType)
			if price < best {
				best = price
			}
		}
		return best
	}

	// IT-1: Issue #22 core regression — small pods must get the cheapest small instance type,
	// even when larger instance types appear first in the NodePool requirement list.
	It("should pick the cheapest small instance type for minimal pods instead of oversized nodes", Label("pricing-order"), func() {
		zones := setupNodeClass("pricing-order")
		stock := queryLiveStock(zones)
		allSpecs := queryAllECSInstanceSpecs()

		// Curated x86_64 candidate pool spanning 2C, 4C, 8C, and 16C, ordered deliberately large -> small.
		curatedLargeFirst := []string{
			"ecs.r7.4xlarge", "ecs.g7.4xlarge", "ecs.c7.4xlarge",
			"ecs.r7.2xlarge", "ecs.g7.2xlarge", "ecs.c7.2xlarge",
			"ecs.g7.xlarge", "ecs.c7.xlarge", "ecs.g6.xlarge",
			"ecs.g7.large", "ecs.c7.large", "ecs.g6.large", "ecs.c6.large",
			"ecs.u1-c1m2.large", "ecs.u1-c1m4.large",
		}
		var available []discoveredSpec
		for _, name := range curatedLargeFirst {
			spec, ok := allSpecs[name]
			if !ok || spec.GPU > 0 || spec.Arch != v1alpha1.ArchitectureAmd64 {
				continue
			}
			if hasStockInAnyZone(stock, name, zones, v1alpha1.CapacityTypeOnDemand) {
				available = append(available, spec)
			}
		}
		var hasSmall, hasLarge bool
		for _, s := range available {
			if s.CPU <= 2 {
				hasSmall = true
			}
			if s.CPU >= 8 {
				hasLarge = true
			}
		}
		if !hasSmall || !hasLarge {
			Skip("region zones do not have both <=2 vCPU and >=8 vCPU curated x86_64 on-demand stock")
		}

		// Deliberately keep large specs at the front of the NodePool requirement values.
		sort.SliceStable(available, func(i, j int) bool { return available[i].CPU > available[j].CPU })
		candidateNames := lo.Map(available, func(s discoveredSpec, _ int) string { return s.Name })

		configureSelectionPool("pricing-order", []string{v1alpha1.CapacityTypeOnDemand}, candidateNames)

		// Replay Issue #22: two pause pods with no resource requests.
		replicas := int32(2)
		deploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "sel-pricing-order-pause", Namespace: "default"},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "sel-pricing-order-pause"}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "sel-pricing-order-pause"}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:  "pause",
							Image: instanceSelectionPauseImage,
						}},
						NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
					},
				},
			},
		}

		By("creating NodePool (large-first candidate list) and 2 minimal pause pods")
		env.ExpectCreated(nodePool, deploy)

		selector := labels.SelectorFromSet(deploy.Spec.Selector.MatchLabels)
		env.EventuallyExpectHealthyPodCount(selector, 2)
		nodes := env.EventuallyExpectCreatedNodeCount("==", 1)

		chosenType := nodes[0].Labels[corev1.LabelInstanceTypeStable]
		chosenSpec, ok := allSpecs[chosenType]
		Expect(ok).To(BeTrue(), "unknown chosen instance type %q", chosenType)

		By(fmt.Sprintf("verifying chosen instance type %s (%d vCPU) is a small, cheap node rather than >=8 vCPU", chosenType, chosenSpec.CPU))
		Expect(chosenSpec.CPU).To(BeNumerically("<=", 2),
			"expected a <=2 vCPU node for two pause pods, but Karpenter provisioned %s (%d vCPU)", chosenType, chosenSpec.CPU)
		Expect(chosenSpec.GPU).To(Equal(int32(0)), "expected non-GPU instance type")
	})

	// IT-2: GPU avoidance — pods with no GPU request must never land on a GPU instance type
	// even when the GPU type has equal or fewer vCPUs than general-purpose candidates.
	It("should not select a GPU instance type for CPU-only pods", Label("gpu-avoidance"), func() {
		zones := setupNodeClass("gpu-avoidance")
		stock := queryLiveStock(zones)
		allSpecs := queryAllECSInstanceSpecs()

		var gpuSpec *discoveredSpec
		for _, name := range testGPUInstanceTypes() {
			if s, ok := allSpecs[name]; ok && s.GPU > 0 && s.CPU >= 4 && s.Arch == v1alpha1.ArchitectureAmd64 &&
				hasStockInAnyZone(stock, name, zones, v1alpha1.CapacityTypeOnDemand) {
				cp := s
				gpuSpec = &cp
				break
			}
		}
		if gpuSpec == nil {
			// Auto-discover any small x86_64 GPU instance type with on-demand stock in the cluster zones.
			var gpuCandidates []discoveredSpec
			for _, s := range allSpecs {
				if s.GPU > 0 && s.CPU >= 4 && s.CPU <= 8 && s.Arch == v1alpha1.ArchitectureAmd64 &&
					hasStockInAnyZone(stock, s.Name, zones, v1alpha1.CapacityTypeOnDemand) {
					gpuCandidates = append(gpuCandidates, s)
				}
			}
			sort.Slice(gpuCandidates, func(i, j int) bool {
				if gpuCandidates[i].CPU != gpuCandidates[j].CPU {
					return gpuCandidates[i].CPU < gpuCandidates[j].CPU
				}
				return gpuCandidates[i].Name < gpuCandidates[j].Name
			})
			if len(gpuCandidates) > 0 {
				gpuSpec = &gpuCandidates[0]
			}
		}
		if gpuSpec == nil {
			Skip("no in-stock 4-8 vCPU x86_64 GPU instance type available in cluster zones")
		}

		// Pick a general-purpose x86_64 type with CPU >= gpuSpec.CPU (4C or 8C).
		var generalSpec *discoveredSpec
		for _, name := range []string{"ecs.c7.xlarge", "ecs.g7.xlarge", "ecs.c6.xlarge", "ecs.g6.xlarge", "ecs.g7.2xlarge", "ecs.c7.2xlarge"} {
			if s, ok := allSpecs[name]; ok && s.GPU == 0 && s.CPU >= gpuSpec.CPU &&
				hasStockInAnyZone(stock, name, zones, v1alpha1.CapacityTypeOnDemand) {
				cp := s
				generalSpec = &cp
				break
			}
		}
		if generalSpec == nil {
			Skip("no suitable general-purpose x86_64 instance type with stock found")
		}

		// Place GPU spec first to ensure ordering relies on price/GPU rather than slice order.
		configureSelectionPool("gpu-avoidance", []string{v1alpha1.CapacityTypeOnDemand}, []string{gpuSpec.Name, generalSpec.Name})

		pod := coretest.Pod(coretest.PodOptions{
			Image: instanceSelectionPauseImage,
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			},
			NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
		})

		By(fmt.Sprintf("creating NodePool with GPU=%s and General=%s for a CPU-only pod", gpuSpec.Name, generalSpec.Name))
		env.ExpectCreated(nodePool, pod)
		env.EventuallyExpectHealthy(pod)
		nodes := env.EventuallyExpectCreatedNodeCount("==", 1)

		chosenType := nodes[0].Labels[corev1.LabelInstanceTypeStable]
		Expect(chosenType).To(Equal(generalSpec.Name),
			"CPU-only pod must choose general-purpose %s instead of GPU instance %s", generalSpec.Name, gpuSpec.Name)
	})

	// IT-4: Dual capacity types [on-demand, spot] prefer cheaper spot when spot is in stock.
	It("should prefer spot when NodePool allows both on-demand and spot and spot has stock", Label("spot-preferred"), func() {
		zones := setupNodeClass("spot-preferred")
		stock := queryLiveStock(zones)

		var dualStockTypes []string
		for _, name := range []string{"ecs.c7.large", "ecs.g7.large", "ecs.c7.xlarge", "ecs.g7.xlarge", "ecs.c6.xlarge", "ecs.g6.xlarge"} {
			if hasStockInAnyZone(stock, name, zones, v1alpha1.CapacityTypeSpot) &&
				hasStockInAnyZone(stock, name, zones, v1alpha1.CapacityTypeOnDemand) {
				dualStockTypes = append(dualStockTypes, name)
			}
		}
		if len(dualStockTypes) == 0 {
			Skip("no curated x86_64 instance type has both spot and on-demand stock in cluster zones")
		}

		configureSelectionPool("spot-preferred", []string{v1alpha1.CapacityTypeOnDemand, v1alpha1.CapacityTypeSpot}, dualStockTypes)
		pod := coretest.Pod(coretest.PodOptions{
			Image: instanceSelectionPauseImage,
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
		})

		env.ExpectCreated(nodePool, pod)
		env.EventuallyExpectHealthy(pod)
		nodes := env.EventuallyExpectCreatedNodeCount("==", 1)
		Expect(nodes[0].Labels).To(HaveKeyWithValue(v1alpha1.LabelCapacityType, v1alpha1.CapacityTypeSpot))
	})

	// IT-5: Issue #25 core regression — when NodePool allows [on-demand, spot] and the matched
	// instance type has no spot stock (only on-demand), Karpenter falls back to on-demand cleanly.
	It("should fall back to on-demand when NodePool allows both capacity types but spot has no stock", Label("spot-fallback"), func() {
		zones := setupNodeClass("spot-fallback")
		stock := queryLiveStock(zones)
		allSpecs := queryAllECSInstanceSpecs()

		odOnlySpec := findOnDemandOnlySpec(allSpecs, stock, zones)
		if odOnlySpec == nil {
			Skip("no x86_64 on-demand-only (no spot stock) instance type discovered in cluster zones; set TEST_OD_ONLY_INSTANCE_TYPES to override")
		}

		configureSelectionPool("spot-fallback", []string{v1alpha1.CapacityTypeOnDemand, v1alpha1.CapacityTypeSpot}, []string{odOnlySpec.Name})
		pod := coretest.Pod(coretest.PodOptions{
			Image: instanceSelectionPauseImage,
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
		})

		By(fmt.Sprintf("launching pod on %s (on-demand in stock, no spot stock) with [on-demand, spot] allowed", odOnlySpec.Name))
		env.ExpectCreated(nodePool, pod)
		env.EventuallyExpectHealthy(pod)

		nodes := env.EventuallyExpectCreatedNodeCount("==", 1)
		Expect(nodes[0].Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, odOnlySpec.Name))
		Expect(nodes[0].Labels).To(HaveKeyWithValue(v1alpha1.LabelCapacityType, v1alpha1.CapacityTypeOnDemand))

		ncList := &karpv1.NodeClaimList{}
		Expect(env.Client.List(env.Context, ncList)).To(Succeed())
		Expect(len(ncList.Items)).To(Equal(1), "expected single clean NodeClaim without blind spot retry storm")
	})

	// IT-6: Spot price guard (equivalent to AWS SpotInstanceFilter) — must pick a cheap small
	// on-demand instance instead of a more-expensive oversized spot instance.
	It("should choose a cheaper small on-demand instance over a more expensive oversized spot instance", Label("spot-price-guard"), func() {
		zones := setupNodeClass("spot-price-guard")
		stock := queryLiveStock(zones)
		allSpecs := queryAllECSInstanceSpecs()

		smallOD := findOnDemandOnlySpec(allSpecs, stock, zones)
		if smallOD == nil || smallOD.CPU > 4 {
			Skip("no <=4 vCPU x86_64 on-demand-only instance type found in cluster zones")
		}
		smallODPrice := resolveReferencePrice(*smallOD, zones, v1alpha1.CapacityTypeOnDemand)

		// Find a >=16 vCPU spot-capable instance whose spot price is strictly higher than smallODPrice.
		var bigSpot *discoveredSpec
		for _, name := range []string{"ecs.r7.4xlarge", "ecs.g7.4xlarge", "ecs.r7.8xlarge", "ecs.g7.8xlarge", "ecs.c7.8xlarge"} {
			s, ok := allSpecs[name]
			if !ok || s.CPU < 16 || s.GPU > 0 || !hasStockInAnyZone(stock, name, zones, v1alpha1.CapacityTypeSpot) {
				continue
			}
			spotPrice := resolveReferencePrice(s, zones, v1alpha1.CapacityTypeSpot)
			if spotPrice > smallODPrice {
				cp := s
				bigSpot = &cp
				break
			}
		}
		if bigSpot == nil {
			Skip("no oversized spot instance type priced strictly higher than small on-demand type found")
		}

		// List bigSpot first to verify price ordering selects smallOD on-demand.
		configureSelectionPool("spot-price-guard", []string{v1alpha1.CapacityTypeOnDemand, v1alpha1.CapacityTypeSpot}, []string{bigSpot.Name, smallOD.Name})
		pod := coretest.Pod(coretest.PodOptions{
			Image: instanceSelectionPauseImage,
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
		})

		By(fmt.Sprintf("competing small on-demand %s against oversized spot %s", smallOD.Name, bigSpot.Name))
		env.ExpectCreated(nodePool, pod)
		env.EventuallyExpectHealthy(pod)

		nodes := env.EventuallyExpectCreatedNodeCount("==", 1)
		Expect(nodes[0].Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, smallOD.Name))
		Expect(nodes[0].Labels).To(HaveKeyWithValue(v1alpha1.LabelCapacityType, v1alpha1.CapacityTypeOnDemand))
	})

	// IT-7: Spot-only constraint safety — when NodePool only allows [spot] and no spot stock exists,
	// Karpenter must NEVER fall back to on-demand.
	It("should never fall back to on-demand when NodePool only allows spot", Label("spot-only-no-fallback"), func() {
		zones := setupNodeClass("spot-only")
		stock := queryLiveStock(zones)
		allSpecs := queryAllECSInstanceSpecs()

		odOnlySpec := findOnDemandOnlySpec(allSpecs, stock, zones)
		if odOnlySpec == nil {
			Skip("no x86_64 on-demand-only (no spot stock) instance type discovered in cluster zones")
		}

		configureSelectionPool("spot-only", []string{v1alpha1.CapacityTypeSpot}, []string{odOnlySpec.Name})
		pod := coretest.Pod(coretest.PodOptions{
			Image: instanceSelectionPauseImage,
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
		})

		By(fmt.Sprintf("creating spot-only NodePool on %s (no spot stock) and verifying zero on-demand nodes are launched", odOnlySpec.Name))
		env.ExpectCreated(nodePool, pod)

		Consistently(func(g Gomega) {
			created := env.Monitor.CreatedNodes()
			for _, n := range created {
				g.Expect(n.Labels[v1alpha1.LabelCapacityType]).NotTo(Equal(v1alpha1.CapacityTypeOnDemand),
					"spot-only NodePool must never launch an on-demand node")
			}
			currentPod, err := env.KubeClient.CoreV1().Pods(pod.Namespace).Get(env.Context, pod.Name, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(currentPod.Status.Phase).To(Equal(corev1.PodPending))
		}).WithTimeout(90 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
	})

	// IT-8: Issue #26 regression — single-zone stockout relaxes soft topologySpreadConstraints
	// (ScheduleAnyway) onto the stocked zone without runaway NodeClaims or false drift eviction.
	It("should relax soft topologySpreadConstraints to an available zone when preferred zone has no stock", Label("ice-zone-relaxation"), func() {
		zones := setupNodeClass("ice-zone")
		if len(zones) < 2 {
			Skip("at least 2 configured zones on ECSNodeClass are required for zone-relaxation test")
		}
		stock := queryLiveStock(zones)
		allSpecs := queryAllECSInstanceSpecs()

		spec, stockedZone, emptyZone, capType := findSingleZoneStockedSpec(allSpecs, stock, zones)
		if spec == nil {
			Skip("no x86_64 instance type found that is in stock in one cluster zone and out of stock in another; set TEST_SINGLE_ZONE_INSTANCE_TYPE to override")
		}

		// Limit NodePool to the two target zones and the single-zone-stocked spec.
		configureSelectionPool("ice-zone", []string{capType}, []string{spec.Name})
		nodePool.Spec.Template.Spec.Requirements = append(nodePool.Spec.Template.Spec.Requirements,
			karpv1.NodeSelectorRequirementWithMinValues{
				NodeSelectorRequirement: corev1.NodeSelectorRequirement{
					Key:      corev1.LabelTopologyZone,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{emptyZone, stockedZone},
				},
			},
		)

		// Use hostname podAntiAffinity so 2 replicas require 2 distinct nodes regardless of
		// DaemonSet CPU/memory overhead on the chosen instance type.
		appLabels := map[string]string{"app": "sel-ice-zone-spread"}
		one := int32(1)
		deploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "sel-ice-zone-spread", Namespace: "default"},
			Spec: appsv1.DeploymentSpec{
				Replicas: &one,
				Selector: &metav1.LabelSelector{MatchLabels: appLabels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: appLabels},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:  "pause",
							Image: instanceSelectionPauseImage,
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("128Mi"),
								},
							},
						}},
						Affinity: &corev1.Affinity{
							PodAntiAffinity: &corev1.PodAntiAffinity{
								RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
									LabelSelector: &metav1.LabelSelector{MatchLabels: appLabels},
									TopologyKey:   corev1.LabelHostname,
								}},
							},
						},
						TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
							MaxSkew:           1,
							TopologyKey:       corev1.LabelTopologyZone,
							WhenUnsatisfiable: corev1.ScheduleAnyway,
							LabelSelector:     &metav1.LabelSelector{MatchLabels: appLabels},
						}},
						NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
					},
				},
			},
		}

		By(fmt.Sprintf("deploying 1 replica on %s (%s): stockedZone=%s, emptyZone=%s", spec.Name, capType, stockedZone, emptyZone))
		env.ExpectCreated(nodePool, deploy)

		selector := labels.SelectorFromSet(appLabels)
		env.EventuallyExpectHealthyPodCount(selector, 1)
		firstNodes := env.EventuallyExpectCreatedNodeCount("==", 1)
		firstNodeName := firstNodes[0].Name
		Expect(firstNodes[0].Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, stockedZone))

		By("scaling to 2 replicas so soft topologySpreadConstraints prefers emptyZone first, then relaxes to stockedZone")
		Eventually(func(g Gomega) {
			cur := &appsv1.Deployment{}
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(deploy), cur)).To(Succeed())
			two := int32(2)
			cur.Spec.Replicas = &two
			g.Expect(env.Client.Update(env.Context, cur)).To(Succeed())
		}).WithTimeout(30 * time.Second).Should(Succeed())

		env.EventuallyExpectHealthyPodCount(selector, 2)
		nodes := env.EventuallyExpectCreatedNodeCount("==", 2)
		for _, n := range nodes {
			Expect(n.Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, stockedZone))
		}

		By("verifying no runaway NodeClaim loop and original node was not falsely drifted/evicted")
		ncList := &karpv1.NodeClaimList{}
		Expect(env.Client.List(env.Context, ncList)).To(Succeed())
		Expect(len(ncList.Items)).To(BeNumerically("<=", 4), "expected bounded NodeClaims without Issue #26 infinite loop")

		firstNode := &corev1.Node{}
		Expect(env.Client.Get(env.Context, client.ObjectKey{Name: firstNodeName}, firstNode)).To(Succeed())
		Expect(firstNode.DeletionTimestamp).To(BeNil(), "existing running node must not be evicted by false drift")
	})

	// IT-9: Pricing refresh controller health & zero throttling during normal operation.
	It("should run background pricing refresh cleanly without throttling storms or panics", Label("pricing-refresh"), func() {
		startTime := metav1.NewTime(time.Now().Add(-10 * time.Second))
		zones := setupNodeClass("pricing-refresh")
		stock := queryLiveStock(zones)

		var candidates []string
		for _, name := range []string{"ecs.c7.large", "ecs.g7.large", "ecs.g7.xlarge"} {
			if hasStockInAnyZone(stock, name, zones, v1alpha1.CapacityTypeOnDemand) {
				candidates = append(candidates, name)
			}
		}
		if len(candidates) == 0 {
			candidates = testInstanceTypes()
		}

		configureSelectionPool("pricing-refresh", []string{v1alpha1.CapacityTypeOnDemand, v1alpha1.CapacityTypeSpot}, candidates)
		pod := coretest.Pod(coretest.PodOptions{
			Image: instanceSelectionPauseImage,
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
		})

		env.ExpectCreated(nodePool, pod)
		env.EventuallyExpectHealthy(pod)

		By("inspecting karpenter controller logs since test start for pricing throttling storms or panics")
		pods, err := env.KubeClient.CoreV1().Pods("karpenter").List(env.Context, metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).NotTo(BeEmpty(), "expected running karpenter controller pod")

		var combinedLogs strings.Builder
		for _, kp := range pods.Items {
			stream, logErr := env.KubeClient.CoreV1().Pods("karpenter").GetLogs(kp.Name, &corev1.PodLogOptions{
				SinceTime: &startTime,
			}).Stream(env.Context)
			if logErr != nil {
				continue
			}
			data, _ := io.ReadAll(stream)
			_ = stream.Close()
			combinedLogs.Write(data)
		}

		logs := combinedLogs.String()
		Expect(logs).NotTo(ContainSubstring("panic:"), "controller logs must not contain panics")
		Expect(logs).NotTo(ContainSubstring("ECS DescribePrice throttled repeatedly"), "on-demand pricing refresh should not trip throttling breaker")
		Expect(logs).NotTo(ContainSubstring("ECS DescribeSpotPriceHistory throttled repeatedly"), "spot pricing refresh should not trip throttling breaker")
	})

	// IT-10: Mixed compatible + incompatible (instanceType, systemDisk.category) fallback,
	// plus cross-NodeClass cache isolation (incompatible disk on NodeClass A must NOT poison NodeClass B).
	It("should fall back from disk-incompatible to compatible instance type without poisoning other NodeClasses", Label("disk-compat-fallback"), func() {
		zones := setupNodeClass("disk-compat-base")
		stock := queryLiveStock(zones)
		allSpecs := queryAllECSInstanceSpecs()

		targetZone, incompatSpec, compatSpec := findDiskCompatPair(env, allSpecs, stock, zones, "cloud_efficiency")
		if targetZone == "" || incompatSpec == nil || compatSpec == nil {
			Skip("no (incompatible, compatible) x86_64 instance type pair found for cloud_efficiency in cluster zones")
		}

		// NodeClass A: uses cloud_efficiency in targetZone
		diskSize := int32(40)
		effNC := nodeClass.DeepCopy()
		effNC.ObjectMeta = metav1.ObjectMeta{Name: "scale-sel-disk-compat-eff"}
		effNC.Status = v1alpha1.ECSNodeClassStatus{}
		effNC.Spec.Tags = env.TestTags("sel-disk-compat-eff")
		effNC.Spec.SystemDisk = &v1alpha1.SystemDiskSpec{
			Category: "cloud_efficiency",
			Size:     &diskSize,
		}

		effNP := env.DefaultNodePool(effNC)
		effNP.Name = "scale-sel-pool-disk-compat-eff"
		effNP.Spec.Template.Spec.NodeClassRef = &karpv1.NodeClassReference{
			Group: "karpenter.alibabacloud.com",
			Kind:  "ECSNodeClass",
			Name:  effNC.Name,
		}
		effNP.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      v1alpha1.LabelCapacityType,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{v1alpha1.CapacityTypeOnDemand},
			}},
			{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      corev1.LabelTopologyZone,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{targetZone},
			}},
			{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      corev1.LabelInstanceTypeStable,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{incompatSpec.Name, compatSpec.Name},
			}},
		}

		// NodeClass B: uses cloud_essd in the SAME targetZone with ONLY incompatSpec
		essdNC := nodeClass.DeepCopy()
		essdNC.ObjectMeta = metav1.ObjectMeta{Name: "scale-sel-disk-compat-essd"}
		essdNC.Status = v1alpha1.ECSNodeClassStatus{}
		essdNC.Spec.Tags = env.TestTags("sel-disk-compat-essd")
		essdNC.Spec.SystemDisk = &v1alpha1.SystemDiskSpec{
			Category: "cloud_essd",
			Size:     &diskSize,
		}

		essdNP := env.DefaultNodePool(essdNC)
		essdNP.Name = "scale-sel-pool-disk-compat-essd"
		essdNP.Spec.Template.Spec.NodeClassRef = &karpv1.NodeClassReference{
			Group: "karpenter.alibabacloud.com",
			Kind:  "ECSNodeClass",
			Name:  essdNC.Name,
		}
		essdNP.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      v1alpha1.LabelCapacityType,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{v1alpha1.CapacityTypeOnDemand},
			}},
			{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      corev1.LabelTopologyZone,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{targetZone},
			}},
			{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      corev1.LabelInstanceTypeStable,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{incompatSpec.Name},
			}},
		}

		podEff := coretest.Pod(coretest.PodOptions{
			Image: instanceSelectionPauseImage,
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			NodeSelector: map[string]string{karpv1.NodePoolLabelKey: effNP.Name},
		})
		podESSD := coretest.Pod(coretest.PodOptions{
			Image: instanceSelectionPauseImage,
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			NodeSelector: map[string]string{karpv1.NodePoolLabelKey: essdNP.Name},
		})

		DeferCleanup(func() {
			_ = env.Client.Delete(env.Context, podEff)
			_ = env.Client.Delete(env.Context, podESSD)
			_ = env.Client.Delete(env.Context, effNP)
			_ = env.Client.Delete(env.Context, essdNP)
			_ = env.Client.Delete(env.Context, effNC)
			_ = env.Client.Delete(env.Context, essdNC)
		})

		By(fmt.Sprintf("launching pod on cloud_efficiency NodeClass in %s with [incompatible=%s, compatible=%s]",
			targetZone, incompatSpec.Name, compatSpec.Name))
		env.ExpectCreated(effNC, effNP, podEff)
		env.EventuallyExpectHealthy(podEff)

		nodesAfterEff := env.EventuallyExpectCreatedNodeCount("==", 1)
		Expect(nodesAfterEff[0].Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, compatSpec.Name),
			"expected fallback to cloud_efficiency-compatible instance type %s", compatSpec.Name)

		By(fmt.Sprintf("verifying %s is NOT globally poisoned by immediately launching it on a cloud_essd NodeClass in %s",
			incompatSpec.Name, targetZone))
		env.ExpectCreated(essdNC, essdNP, podESSD)
		env.EventuallyExpectHealthy(podESSD)

		nodesAfterESSD := env.EventuallyExpectCreatedNodeCount("==", 2)
		var essdNode *corev1.Node
		for _, n := range nodesAfterESSD {
			if n.Labels[karpv1.NodePoolLabelKey] == essdNP.Name {
				essdNode = n
				break
			}
		}
		Expect(essdNode).NotTo(BeNil(), "expected node launched for cloud_essd NodePool")
		Expect(essdNode.Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, incompatSpec.Name))
	})

	// IT-11: All-incompatible (instanceType, systemDisk.category) must surface the real
	// disk incompatibility error and NOT churn NodeClaims via InsufficientCapacityError.
	It("should surface real configuration error without NodeClaim churn when all candidates are disk-incompatible", Label("disk-incompat-no-churn"), func() {
		startTime := metav1.NewTime(time.Now().Add(-5 * time.Second))
		zones := setupNodeClass("disk-incompat-base")
		stock := queryLiveStock(zones)
		allSpecs := queryAllECSInstanceSpecs()

		targetZone, incompatSpec, _ := findDiskCompatPair(env, allSpecs, stock, zones, "cloud_efficiency")
		if targetZone == "" || incompatSpec == nil {
			Skip("no cloud_efficiency-incompatible x86_64 instance type found in cluster zones")
		}

		diskSize := int32(40)
		effNC := nodeClass.DeepCopy()
		effNC.ObjectMeta = metav1.ObjectMeta{Name: "scale-sel-disk-incompat-only"}
		effNC.Status = v1alpha1.ECSNodeClassStatus{}
		effNC.Spec.Tags = env.TestTags("sel-disk-incompat-only")
		effNC.Spec.SystemDisk = &v1alpha1.SystemDiskSpec{
			Category: "cloud_efficiency",
			Size:     &diskSize,
		}

		effNP := env.DefaultNodePool(effNC)
		effNP.Name = "scale-sel-pool-disk-incompat-only"
		effNP.Spec.Template.Spec.NodeClassRef = &karpv1.NodeClassReference{
			Group: "karpenter.alibabacloud.com",
			Kind:  "ECSNodeClass",
			Name:  effNC.Name,
		}
		effNP.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      v1alpha1.LabelCapacityType,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{v1alpha1.CapacityTypeOnDemand},
			}},
			{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      corev1.LabelTopologyZone,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{targetZone},
			}},
			{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      corev1.LabelInstanceTypeStable,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{incompatSpec.Name},
			}},
		}

		pod := coretest.Pod(coretest.PodOptions{
			Image: instanceSelectionPauseImage,
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			NodeSelector: map[string]string{karpv1.NodePoolLabelKey: effNP.Name},
		})

		DeferCleanup(func() {
			_ = env.Client.Delete(env.Context, pod)
			_ = env.Client.Delete(env.Context, effNP)
			_ = env.Client.Delete(env.Context, effNC)
		})

		By(fmt.Sprintf("creating all-incompatible NodePool (%s + cloud_efficiency in %s)", incompatSpec.Name, targetZone))
		env.ExpectCreated(effNC, effNP, pod)

		// Wait for the initial NodeClaim to be created and record its UID.
		var firstUID string
		Eventually(func(g Gomega) {
			ncList := &karpv1.NodeClaimList{}
			g.Expect(env.Client.List(env.Context, ncList, client.MatchingLabels{karpv1.NodePoolLabelKey: effNP.Name})).To(Succeed())
			g.Expect(ncList.Items).To(HaveLen(1), "expected exactly one NodeClaim to be created")
			firstUID = string(ncList.Items[0].UID)
		}).WithTimeout(2 * time.Minute).WithPolling(3 * time.Second).Should(Succeed())

		// Verify controller does NOT treat disk incompatibility as InsufficientCapacityError
		// (which would delete and recreate the NodeClaim in a rapid churn loop).
		By("verifying the same NodeClaim persists via backoff without ICE delete/recreate churn")
		Consistently(func(g Gomega) {
			ncList := &karpv1.NodeClaimList{}
			g.Expect(env.Client.List(env.Context, ncList, client.MatchingLabels{karpv1.NodePoolLabelKey: effNP.Name})).To(Succeed())
			g.Expect(ncList.Items).To(HaveLen(1), "disk-incompatible NodeClaim must not churn into multiple NodeClaims")
			g.Expect(string(ncList.Items[0].UID)).To(Equal(firstUID),
				"NodeClaim UID changed — controller erroneously deleted & recreated it as InsufficientCapacityError")

			curPod := &corev1.Pod{}
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(pod), curPod)).To(Succeed())
			g.Expect(curPod.Status.Phase).To(Equal(corev1.PodPending))
		}).WithTimeout(45 * time.Second).WithPolling(5 * time.Second).Should(Succeed())

		By("verifying Karpenter controller logs surface the real disk incompatibility error")
		Eventually(func(g Gomega) {
			pods, err := env.KubeClient.CoreV1().Pods("karpenter").List(env.Context, metav1.ListOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			var combined strings.Builder
			for _, kp := range pods.Items {
				stream, logErr := env.KubeClient.CoreV1().Pods("karpenter").GetLogs(kp.Name, &corev1.PodLogOptions{
					SinceTime: &startTime,
				}).Stream(env.Context)
				if logErr != nil {
					continue
				}
				data, _ := io.ReadAll(stream)
				_ = stream.Close()
				combined.Write(data)
			}
			logs := combined.String()
			g.Expect(logs).To(ContainSubstring("no compatible offering found for nodeclass configuration"),
				"expected real non-ICE configuration error in controller logs")
			g.Expect(logs).To(Or(
				ContainSubstring("InvalidSystemDiskCategory.ValueNotSupported"),
				ContainSubstring("InvalidInstanceType.NotSupportDiskCategory"),
			), "expected original ECS disk category error code in controller logs")
		}).WithTimeout(30 * time.Second).WithPolling(3 * time.Second).Should(Succeed())
	})

	// IT-12: Batched pricing controller (controller-owned RequeueAfter pacing) refreshes
	// > DefaultBatchSize (5) instance types across OD + Spot and handles incremental NodePools.
	It("should refresh pricing across multiple controller batches and incremental NodePools without throttling", Label("pricing-controller-batch"), func() {
		startTime := metav1.NewTime(time.Now().Add(-10 * time.Second))
		zones := setupNodeClass("pricing-batch")
		stock := queryLiveStock(zones)
		allSpecs := queryAllECSInstanceSpecs()

		// Collect >= 8 distinct x86_64 non-GPU instance types (strictly > DefaultBatchSize=5)
		// guaranteeing both small (2C) and larger (4C/8C) specs in Pool 1, plus incremental types in Pool 2.
		smallPool := []string{"ecs.g7.large", "ecs.c7.large", "ecs.g6.large", "ecs.c6.large", "ecs.c5.large", "ecs.g5.large", "ecs.u1-c1m2.large", "ecs.u1-c1m4.large"}
		largePool := []string{"ecs.r7.2xlarge", "ecs.g7.2xlarge", "ecs.c7.2xlarge", "ecs.r7.xlarge", "ecs.g7.xlarge", "ecs.c7.xlarge", "ecs.g6.xlarge", "ecs.c6.xlarge"}
		var smallAvail, largeAvail []string
		for _, name := range smallPool {
			s, ok := allSpecs[name]
			if ok && s.Arch == v1alpha1.ArchitectureAmd64 && s.GPU == 0 && s.MemoryGiB >= 4 && hasStockInAnyZone(stock, name, zones, v1alpha1.CapacityTypeOnDemand) {
				smallAvail = append(smallAvail, name)
			}
		}
		for _, name := range largePool {
			s, ok := allSpecs[name]
			if ok && s.Arch == v1alpha1.ArchitectureAmd64 && s.GPU == 0 && s.MemoryGiB >= 4 && hasStockInAnyZone(stock, name, zones, v1alpha1.CapacityTypeOnDemand) {
				largeAvail = append(largeAvail, name)
			}
		}
		if len(smallAvail) < 3 || len(smallAvail)+len(largeAvail) < 9 {
			Skip(fmt.Sprintf("need >=3 small and >=9 total stocked x86_64 instance types for multi-batch pricing test, found small=%d large=%d", len(smallAvail), len(largeAvail)))
		}

		// Pool 1: >= 7 types (> DefaultBatchSize=5) mixing large first + small last -> proves batched pricing picks <=2 vCPU.
		// Pool 2: 2 distinct types NOT in Pool 1 -> proves incremental refresh on newly added NodePool.
		pool2Types := smallAvail[len(smallAvail)-2:]
		smallForPool1 := smallAvail[:len(smallAvail)-2]
		var pool1Types []string
		for _, name := range largeAvail {
			pool1Types = append(pool1Types, name)
			if len(pool1Types)+len(smallForPool1) >= 8 {
				break
			}
		}
		pool1Types = append(pool1Types, smallForPool1...)
		if len(pool1Types) < 7 {
			Skip(fmt.Sprintf("need >=7 instance types in Pool 1 (> DefaultBatchSize=5), got %d", len(pool1Types)))
		}

		configureSelectionPool("pricing-batch-1", []string{v1alpha1.CapacityTypeOnDemand, v1alpha1.CapacityTypeSpot}, pool1Types)
		pool2 := env.DefaultNodePool(nodeClass)
		pool2.Name = "scale-sel-pool-pricing-batch-2"
		pool2.Spec.Template.Spec.NodeClassRef = &karpv1.NodeClassReference{
			Group: "karpenter.alibabacloud.com",
			Kind:  "ECSNodeClass",
			Name:  nodeClass.Name,
		}
		pool2.Spec.Template.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{
			{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      v1alpha1.LabelCapacityType,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{v1alpha1.CapacityTypeOnDemand},
			}},
			{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
				Key:      corev1.LabelInstanceTypeStable,
				Operator: corev1.NodeSelectorOpIn,
				Values:   pool2Types,
			}},
		}

		pod1 := coretest.Pod(coretest.PodOptions{
			Image: instanceSelectionPauseImage,
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
		})
		pod2 := coretest.Pod(coretest.PodOptions{
			Image: instanceSelectionPauseImage,
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			NodeSelector: map[string]string{karpv1.NodePoolLabelKey: pool2.Name},
		})

		DeferCleanup(func() {
			_ = env.Client.Delete(env.Context, pod2)
			_ = env.Client.Delete(env.Context, pool2)
		})

		By(fmt.Sprintf("creating NodePool 1 with %d instance types (> DefaultBatchSize=5) and allowing batched pricing refresh", len(pool1Types)))
		env.ExpectCreated(nodePool)
		// Allow ~6s for controller batched RequeueAfter (1s/batch) to populate OD+Spot batches.
		time.Sleep(6 * time.Second)

		env.ExpectCreated(pod1)
		env.EventuallyExpectHealthy(pod1)
		nodes1 := env.EventuallyExpectCreatedNodeCount("==", 1)
		chosen1 := allSpecs[nodes1[0].Labels[corev1.LabelInstanceTypeStable]]
		Expect(chosen1.CPU).To(BeNumerically("<=", 2),
			"batched pricing controller should guide scheduler to cheapest small (<=2 vCPU) type, got %s (%d vCPU)", chosen1.Name, chosen1.CPU)

		By(fmt.Sprintf("adding NodePool 2 with incremental types %v and verifying incremental refresh + provisioning", pool2Types))
		env.ExpectCreated(pool2, pod2)
		env.EventuallyExpectHealthy(pod2)
		env.EventuallyExpectCreatedNodeCount("==", 2)

		By("verifying Karpenter controller logs show healthy batched pricing refresh with zero throttling storms or panics")
		pods, err := env.KubeClient.CoreV1().Pods("karpenter").List(env.Context, metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).NotTo(BeEmpty())

		var combined strings.Builder
		for _, kp := range pods.Items {
			stream, logErr := env.KubeClient.CoreV1().Pods("karpenter").GetLogs(kp.Name, &corev1.PodLogOptions{
				SinceTime: &startTime,
			}).Stream(env.Context)
			if logErr != nil {
				continue
			}
			data, _ := io.ReadAll(stream)
			_ = stream.Close()
			combined.Write(data)
		}
		logs := combined.String()
		Expect(logs).NotTo(ContainSubstring("panic:"))
		Expect(logs).NotTo(ContainSubstring("ECS DescribePrice throttled repeatedly"))
		Expect(logs).NotTo(ContainSubstring("ECS DescribeSpotPriceHistory throttled repeatedly"))
		Expect(logs).NotTo(ContainSubstring("pricing refresh throttled"))
	})
})

// findDiskCompatPair discovers a zone and a pair of stocked x86_64 non-GPU instance types
// (incompatSpec, compatSpec) where incompatSpec does NOT support diskCategory while compatSpec
// DOES support diskCategory, preferring incompatSpec.CPU <= compatSpec.CPU so price sorting
// naturally attempts incompatSpec first.
func findDiskCompatPair(
	env *environmentcs.Environment,
	allSpecs map[string]discoveredSpec,
	stock liveStockMap,
	zones []string,
	diskCategory string,
) (targetZone string, incompatSpec *discoveredSpec, compatSpec *discoveredSpec) {
	for _, z := range zones {
		resp, err := env.ECSAPI.DescribeAvailableResource(env.Context, &ecs.DescribeAvailableResourceRequest{
			RegionId:            tea.String(env.Region),
			ZoneId:              tea.String(z),
			DestinationResource: tea.String("InstanceType"),
			SystemDiskCategory:  tea.String(diskCategory),
		})
		if err != nil || resp == nil || resp.Body == nil || resp.Body.AvailableZones == nil {
			continue
		}
		diskSupported := map[string]bool{}
		for _, az := range resp.Body.AvailableZones.AvailableZone {
			if az == nil || az.AvailableResources == nil {
				continue
			}
			for _, ar := range az.AvailableResources.AvailableResource {
				if ar == nil || ar.SupportedResources == nil {
					continue
				}
				for _, sr := range ar.SupportedResources.SupportedResource {
					if sr == nil || sr.Value == nil || sr.StatusCategory == nil {
						continue
					}
					if *sr.StatusCategory == "WithStock" || *sr.StatusCategory == "ClosedWithStock" {
						diskSupported[*sr.Value] = true
					}
				}
			}
		}

		var incompats, compats []discoveredSpec
		for name, s := range allSpecs {
			if s.Arch != v1alpha1.ArchitectureAmd64 || s.GPU > 0 || s.CPU < 2 || s.CPU > 4 || s.MemoryGiB < 4 {
				continue
			}
			if strings.HasPrefix(name, "ecs.t5") || strings.HasPrefix(name, "ecs.t6") || strings.HasPrefix(name, "ecs.ebm") || strings.HasPrefix(name, "ecs.scc") {
				continue
			}
			if !stock[name][z][v1alpha1.CapacityTypeOnDemand] {
				continue
			}
			if diskSupported[name] {
				compats = append(compats, s)
			} else {
				incompats = append(incompats, s)
			}
		}
		sortSpecs := func(list []discoveredSpec) {
			sort.Slice(list, func(i, j int) bool {
				if list[i].CPU != list[j].CPU {
					return list[i].CPU < list[j].CPU
				}
				if list[i].MemoryGiB != list[j].MemoryGiB {
					return list[i].MemoryGiB < list[j].MemoryGiB
				}
				return list[i].Name < list[j].Name
			})
		}
		sortSpecs(incompats)
		sortSpecs(compats)

		if len(incompats) > 0 && len(compats) > 0 {
			inc := incompats[0]
			// Pick a compat spec with >= CPU/Memory so incompat is tried first by price ordering
			comp := compats[0]
			for _, c := range compats {
				if c.CPU >= inc.CPU && c.MemoryGiB >= inc.MemoryGiB {
					comp = c
					break
				}
			}
			return z, &inc, &comp
		}
	}
	return "", nil, nil
}

// findOnDemandOnlySpec locates an x86_64 non-GPU instance type that has on-demand stock
// and NO spot stock across all configured zones (honoring TEST_OD_ONLY_INSTANCE_TYPES first).
func findOnDemandOnlySpec(allSpecs map[string]discoveredSpec, stock liveStockMap, zones []string) *discoveredSpec {
	hasStock := func(itName, capType string) bool {
		for _, z := range zones {
			if stock[itName][z][capType] {
				return true
			}
		}
		return false
	}

	if overrides := envList("TEST_OD_ONLY_INSTANCE_TYPES"); len(overrides) > 0 {
		for _, name := range overrides {
			if s, ok := allSpecs[name]; ok && hasStock(name, v1alpha1.CapacityTypeOnDemand) && !hasStock(name, v1alpha1.CapacityTypeSpot) {
				cp := s
				return &cp
			}
		}
	}

	var candidates []discoveredSpec
	for name, s := range allSpecs {
		if s.Arch != v1alpha1.ArchitectureAmd64 || s.GPU > 0 || s.CPU < 2 || s.CPU > 8 || s.MemoryGiB < 4 {
			continue
		}
		// Skip burstable/shared/baremetal special families that may require extra config
		if strings.HasPrefix(name, "ecs.t5") || strings.HasPrefix(name, "ecs.t6") || strings.HasPrefix(name, "ecs.ebm") || strings.HasPrefix(name, "ecs.scc") {
			continue
		}
		if hasStock(name, v1alpha1.CapacityTypeOnDemand) && !hasStock(name, v1alpha1.CapacityTypeSpot) {
			candidates = append(candidates, s)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].CPU != candidates[j].CPU {
			return candidates[i].CPU < candidates[j].CPU
		}
		if candidates[i].MemoryGiB != candidates[j].MemoryGiB {
			return candidates[i].MemoryGiB < candidates[j].MemoryGiB
		}
		return candidates[i].Name < candidates[j].Name
	})
	if len(candidates) == 0 {
		return nil
	}
	return &candidates[0]
}

// findSingleZoneStockedSpec finds an x86_64 non-GPU instance type that has stock in one
// cluster zone and NO stock in another cluster zone (for either spot or on-demand).
func findSingleZoneStockedSpec(allSpecs map[string]discoveredSpec, stock liveStockMap, zones []string) (spec *discoveredSpec, stockedZone, emptyZone, capType string) {
	checkSpec := func(s discoveredSpec, ct string) (string, string, bool) {
		var inStock, outStock string
		for _, z := range zones {
			if stock[s.Name][z][ct] {
				if inStock == "" {
					inStock = z
				}
			} else {
				if outStock == "" {
					outStock = z
				}
			}
		}
		return inStock, outStock, inStock != "" && outStock != ""
	}

	if override := strings.TrimSpace(os.Getenv("TEST_SINGLE_ZONE_INSTANCE_TYPE")); override != "" {
		if s, ok := allSpecs[override]; ok {
			for _, ct := range []string{v1alpha1.CapacityTypeSpot, v1alpha1.CapacityTypeOnDemand} {
				if inZ, outZ, found := checkSpec(s, ct); found {
					cp := s
					return &cp, inZ, outZ, ct
				}
			}
		}
	}

	var specs []discoveredSpec
	for name, s := range allSpecs {
		if s.Arch != v1alpha1.ArchitectureAmd64 || s.GPU > 0 || s.CPU < 2 || s.CPU > 8 || s.MemoryGiB < 4 {
			continue
		}
		if strings.HasPrefix(name, "ecs.t5") || strings.HasPrefix(name, "ecs.t6") || strings.HasPrefix(name, "ecs.ebm") || strings.HasPrefix(name, "ecs.scc") {
			continue
		}
		specs = append(specs, s)
	}
	sort.Slice(specs, func(i, j int) bool {
		if specs[i].CPU != specs[j].CPU {
			return specs[i].CPU < specs[j].CPU
		}
		return specs[i].Name < specs[j].Name
	})

	for _, ct := range []string{v1alpha1.CapacityTypeSpot, v1alpha1.CapacityTypeOnDemand} {
		for _, s := range specs {
			if inZ, outZ, found := checkSpec(s, ct); found {
				cp := s
				return &cp, inZ, outZ, ct
			}
		}
	}
	return nil, "", "", ""
}
