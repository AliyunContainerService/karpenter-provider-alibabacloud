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

package consolidation

import (
	"fmt"
	"sort"
	"time"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
	ecsutil "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/utils/ecs"
	ecs "github.com/alibabacloud-go/ecs-20140526/v5/client"
	"github.com/alibabacloud-go/tea/tea"
	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

type consolidationSpec struct {
	Name string
	CPU  int32
}

var _ = Describe("PriceDrivenConsolidation", Label("price-consolidation"), func() {
	// IT-3: Issue #22 consolidation regression — once offerings carry real/estimated positive prices
	// instead of 0.0, Karpenter replaces an underutilized large node with a cheaper small node.
	It("should replace an underutilized large node with a cheaper smaller instance type", func() {
		configureNodeClass("price-replace", "price-replace")
		env.ExpectCreated(nodeClass)

		// Wait for ECSNodeClass to resolve VSwitches so we probe real stock in the exact configured zones.
		var zones []string
		Eventually(func(g Gomega) {
			nc := &v1alpha1.ECSNodeClass{}
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(nodeClass), nc)).To(Succeed())
			g.Expect(nc.StatusConditions().IsTrue(status.ConditionReady)).To(BeTrue(), "expected ECSNodeClass Ready")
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

		smallSpec, bigSpec := discoverSmallAndLargeOnDemandPair(zones)
		if smallSpec == nil || bigSpec == nil {
			Skip("could not find both a 2 vCPU and a 4-8 vCPU on-demand x86_64 instance type in stock in cluster zones")
		}

		configureNodePool("price-replace")
		restrictNodePoolInstanceTypes(smallSpec.Name, bigSpec.Name)
		nodePool.Spec.Disruption.ConsolidationPolicy = karpv1.ConsolidationPolicyWhenEmptyOrUnderutilized
		nodePool.Spec.Disruption.ConsolidateAfter = karpv1.MustParseNillableDuration("0s")
		env.ExpectCreated(nodePool)

		// bigPod equals smallSpec's full CPU capacity, which exceeds smallSpec allocatable
		// (after kube/DaemonSet overhead) so Karpenter must provision bigSpec, while
		// comfortably fitting on bigSpec alongside DaemonSets and smallDeploy.
		bigPodMilliCPU := int64(smallSpec.CPU) * 1000
		bigPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "consolidation-price-big",
				Namespace: "default",
				Labels:    map[string]string{"app": "consolidation-price-big"},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "pause",
					Image: "registry-cn-hangzhou.ack.aliyuncs.com/acs/pause:3.9",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    *resource.NewMilliQuantity(bigPodMilliCPU, resource.DecimalSI),
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
				}},
				NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
			},
		}
		// smallDeploy MUST be controller-owned (Deployment), because Karpenter consolidation
		// refuses to evict standalone Pods without an owning controller.
		smallLabels := map[string]string{"app": "consolidation-price-small"}
		one := int32(1)
		smallDeploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "consolidation-price-small",
				Namespace: "default",
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: &one,
				Selector: &metav1.LabelSelector{MatchLabels: smallLabels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: smallLabels},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:  "pause",
							Image: "registry-cn-hangzhou.ack.aliyuncs.com/acs/pause:3.9",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("128Mi"),
								},
							},
						}},
						NodeSelector: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name},
					},
				},
			},
		}

		By(fmt.Sprintf("creating bigPod (%dm) and smallDeploy (100m) to provision large node %s", bigPodMilliCPU, bigSpec.Name))
		env.ExpectCreated(bigPod, smallDeploy)
		env.EventuallyExpectHealthy(bigPod)
		smallSelector := labels.SelectorFromSet(smallLabels)
		env.EventuallyExpectHealthyPodCount(smallSelector, 1)

		initialNodes := env.EventuallyExpectCreatedNodeCount("==", 1)
		largeNodeName := initialNodes[0].Name
		Expect(initialNodes[0].Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, bigSpec.Name))

		By(fmt.Sprintf("deleting bigPod so Karpenter consolidates %s (%s) down to cheaper %s", largeNodeName, bigSpec.Name, smallSpec.Name))
		env.ExpectDeleted(bigPod)

		Eventually(func(g Gomega) {
			nodes := env.Monitor.CreatedNodes()
			g.Expect(nodes).To(HaveLen(1), "expected single consolidated node")
			g.Expect(nodes[0].Name).NotTo(Equal(largeNodeName), "expected original large node to be replaced")
			g.Expect(nodes[0].Labels).To(HaveKeyWithValue(corev1.LabelInstanceTypeStable, smallSpec.Name),
				"expected consolidated replacement node to be smaller cheaper type %s", smallSpec.Name)

			podList := &corev1.PodList{}
			g.Expect(env.Client.List(env.Context, podList, client.InNamespace("default"), client.MatchingLabels(smallLabels))).To(Succeed())
			g.Expect(podList.Items).To(HaveLen(1))
			g.Expect(podList.Items[0].Status.Phase).To(Equal(corev1.PodRunning))
			g.Expect(podList.Items[0].Spec.NodeName).To(Equal(nodes[0].Name))
		}).WithTimeout(12 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
	})
})

func discoverSmallAndLargeOnDemandPair(zones []string) (*consolidationSpec, *consolidationSpec) {
	zoneSet := make(map[string]bool, len(zones))
	for _, z := range zones {
		zoneSet[z] = true
	}

	resp, err := env.ECSAPI.DescribeAvailableResource(env.Context, &ecs.DescribeAvailableResourceRequest{
		RegionId:            tea.String(env.Region),
		DestinationResource: tea.String("InstanceType"),
		InstanceChargeType:  tea.String(ecsutil.ChargeTypePostPaid),
		SpotStrategy:        tea.String(ecsutil.SpotStrategyNoSpot),
	})
	Expect(err).NotTo(HaveOccurred(), "DescribeAvailableResource failed")

	inStock := map[string]bool{}
	if resp != nil && resp.Body != nil && resp.Body.AvailableZones != nil {
		for _, az := range resp.Body.AvailableZones.AvailableZone {
			if az == nil || az.ZoneId == nil || !zoneSet[*az.ZoneId] || az.AvailableResources == nil {
				continue
			}
			for _, ar := range az.AvailableResources.AvailableResource {
				if ar == nil || ar.Type == nil || *ar.Type != "InstanceType" || ar.SupportedResources == nil {
					continue
				}
				for _, sr := range ar.SupportedResources.SupportedResource {
					if sr == nil || sr.Value == nil || sr.StatusCategory == nil {
						continue
					}
					if *sr.StatusCategory == "WithStock" || *sr.StatusCategory == "ClosedWithStock" {
						inStock[*sr.Value] = true
					}
				}
			}
		}
	}

	var small, big *consolidationSpec
	for _, cand := range []consolidationSpec{
		{Name: "ecs.c7.large", CPU: 2},
		{Name: "ecs.g7.large", CPU: 2},
		{Name: "ecs.c6.large", CPU: 2},
		{Name: "ecs.g6.large", CPU: 2},
	} {
		if inStock[cand.Name] {
			cp := cand
			small = &cp
			break
		}
	}
	for _, cand := range []consolidationSpec{
		{Name: "ecs.g7.xlarge", CPU: 4},
		{Name: "ecs.c7.xlarge", CPU: 4},
		{Name: "ecs.g6.xlarge", CPU: 4},
		{Name: "ecs.c6.xlarge", CPU: 4},
		{Name: "ecs.g7.2xlarge", CPU: 8},
	} {
		if inStock[cand.Name] {
			cp := cand
			big = &cp
			break
		}
	}
	return small, big
}
