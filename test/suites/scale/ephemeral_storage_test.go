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
	"time"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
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
)

var _ = Describe("EphemeralStorage", Label("ephemeral-storage"), func() {
	configureEphemeralStoragePool := func(suffix string, systemDiskSizeGiB int32) {
		nodeClass.Name = "scale-test-" + suffix
		nodeClass.Spec.Tags = env.TestTags(suffix)
		nodeClass.Spec.SystemDisk = &v1alpha1.SystemDiskSpec{
			Category:         "cloud_essd",
			Size:             lo.ToPtr(systemDiskSizeGiB),
			PerformanceLevel: lo.ToPtr("PL0"),
		}
		// Keep DataDisks empty so nodefs capacity unambiguously reflects SystemDisk.Size.
		nodeClass.Spec.DataDisks = nil

		nodePool.Name = "scale-test-pool-" + suffix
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
					Values:   []string{v1alpha1.CapacityTypeOnDemand},
				},
			},
			{
				NodeSelectorRequirement: corev1.NodeSelectorRequirement{
					Key:      v1alpha1.LabelInstanceType,
					Operator: corev1.NodeSelectorOpIn,
					Values:   testInstanceTypes(),
				},
			},
		}
	}

	It("should scale up from zero and scale out when pods request ephemeral-storage", Label("ephemeral-storage-scale"), func() {
		// Regression test for GitHub issue #19:
		// 1. Scale up from zero when a pod requests 30Gi ephemeral-storage on a 60Gi system disk (allocatable ~53Gi).
		// 2. Scale out a second node when replicas grow to 2 (total 60Gi > 53Gi allocatable),
		//    even though CPU and memory easily fit on one node.
		configureEphemeralStoragePool("ephemeral-scale", 60)

		replicas := int32(1)
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "scale-test-ephemeral-storage",
				Namespace: "default",
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"app": "scale-test-ephemeral-storage",
					},
				},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"app": "scale-test-ephemeral-storage",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "pause",
								Image: "registry-cn-hangzhou.ack.aliyuncs.com/acs/pause:3.9",
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:              resource.MustParse("250m"),
										corev1.ResourceMemory:           resource.MustParse("256Mi"),
										corev1.ResourceEphemeralStorage: resource.MustParse("30Gi"),
									},
								},
							},
						},
						NodeSelector: map[string]string{
							karpv1.NodePoolLabelKey: nodePool.Name,
						},
					},
				},
			},
		}

		By("creating deployment with 1 pod requesting 30Gi ephemeral-storage and waiting for it to be pending")
		env.ExpectCreated(deployment)
		selector := labels.SelectorFromSet(deployment.Spec.Selector.MatchLabels)
		env.EventuallyExpectPendingPodCount(selector, 1)

		By("creating NodePool and ECSNodeClass to trigger scale-up from zero")
		env.ExpectCreated(nodeClass, nodePool)

		By("waiting for NodeClaim to be created and advertising ephemeral-storage capacity/allocatable")
		nodeClaims := env.EventuallyExpectCreatedNodeClaimCount("==", 1)
		Eventually(func(g Gomega) {
			nc := &karpv1.NodeClaim{}
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(nodeClaims[0]), nc)).To(Succeed())
			g.Expect(nc.Status.Capacity).To(HaveKey(corev1.ResourceEphemeralStorage))
			g.Expect(nc.Status.Allocatable).To(HaveKey(corev1.ResourceEphemeralStorage))
			capStorage := nc.Status.Capacity[corev1.ResourceEphemeralStorage]
			allocStorage := nc.Status.Allocatable[corev1.ResourceEphemeralStorage]
			g.Expect(capStorage.Cmp(resource.MustParse("60Gi"))).To(Equal(0), "expected NodeClaim capacity ephemeral-storage=60Gi, got %s", capStorage.String())
			g.Expect(allocStorage.Cmp(resource.MustParse("30Gi"))).To(BeNumerically(">=", 0), "expected NodeClaim allocatable ephemeral-storage>=30Gi, got %s", allocStorage.String())
		}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

		By("waiting for node to initialize and pod to become healthy")
		env.EventuallyExpectCreatedNodeCount("==", 1)
		env.EventuallyExpectInitializedNodeCount("==", 1)
		env.EventuallyExpectHealthyPodCount(selector, 1)

		By("verifying joined node reports real allocatable ephemeral-storage >= 30Gi")
		nodes := env.Monitor.CreatedNodes()
		Expect(nodes).To(HaveLen(1))
		nodeAlloc := nodes[0].Status.Allocatable[corev1.ResourceEphemeralStorage]
		Expect(nodeAlloc.Cmp(resource.MustParse("30Gi"))).To(BeNumerically(">=", 0), "expected node allocatable ephemeral-storage>=30Gi, got %s", nodeAlloc.String())

		By("scaling deployment to 2 replicas so combined 60Gi ephemeral-storage exceeds single node allocatable")
		Eventually(func(g Gomega) {
			current := &appsv1.Deployment{}
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(deployment), current)).To(Succeed())
			two := int32(2)
			current.Spec.Replicas = &two
			g.Expect(env.Client.Update(env.Context, current)).To(Succeed())
		}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).Should(Succeed())

		By("waiting for Karpenter to provision a second node and schedule both pods")
		env.EventuallyExpectCreatedNodeCount("==", 2)
		env.EventuallyExpectInitializedNodeCount("==", 2)
		env.EventuallyExpectHealthyPodCount(selector, 2)

		By("verifying the 2 pods are placed on 2 distinct nodes")
		podList := &corev1.PodList{}
		Expect(env.Client.List(env.Context, podList, &client.ListOptions{
			Namespace:     deployment.Namespace,
			LabelSelector: selector,
		})).To(Succeed())
		nodeNames := make(map[string]struct{})
		for _, p := range podList.Items {
			if p.Spec.NodeName != "" {
				nodeNames[p.Spec.NodeName] = struct{}{}
			}
		}
		Expect(nodeNames).To(HaveLen(2), "expected 2 pods to be scheduled on 2 distinct nodes due to ephemeral-storage limits")
	})

	It("should not provision nodes when pod ephemeral-storage request exceeds systemDisk allocatable", Label("ephemeral-storage-limit"), func() {
		// SystemDisk is 40Gi -> allocatable is 35Gi (40Gi - 4Gi eviction - 1Gi kubeReserved).
		// Requesting 38Gi (< 40Gi raw disk, > 35Gi allocatable) must NOT trigger provisioning.
		configureEphemeralStoragePool("ephemeral-limit", 40)

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "scale-test-ephemeral-oversized",
				Namespace: "default",
				Labels: map[string]string{
					"app": "scale-test-ephemeral-oversized",
				},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "pause",
						Image: "registry-cn-hangzhou.ack.aliyuncs.com/acs/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:              resource.MustParse("250m"),
								corev1.ResourceMemory:           resource.MustParse("256Mi"),
								corev1.ResourceEphemeralStorage: resource.MustParse("38Gi"),
							},
						},
					},
				},
				NodeSelector: map[string]string{
					karpv1.NodePoolLabelKey: nodePool.Name,
				},
			},
		}

		By("creating NodeClass, NodePool, and oversized ephemeral-storage pod")
		env.ExpectCreated(nodeClass, nodePool, pod)

		By("waiting for ECSNodeClass to become Ready")
		Eventually(func(g Gomega) {
			nc := &v1alpha1.ECSNodeClass{}
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(nodeClass), nc)).To(Succeed())
			g.Expect(nc.StatusConditions().IsTrue(status.ConditionReady)).To(BeTrue(), "expected ECSNodeClass Ready condition to be True")
		}).WithTimeout(2 * time.Minute).WithPolling(3 * time.Second).Should(Succeed())

		By("verifying no NodeClaim is created and pod remains Pending")
		Consistently(func(g Gomega) {
			ncList := &karpv1.NodeClaimList{}
			g.Expect(env.Client.List(env.Context, ncList)).To(Succeed())
			g.Expect(ncList.Items).To(BeEmpty(), "expected no NodeClaim to be provisioned for oversized ephemeral-storage request")

			currentPod := &corev1.Pod{}
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(pod), currentPod)).To(Succeed())
			g.Expect(currentPod.Status.Phase).To(Equal(corev1.PodPending))
		}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
	})

	It("should account for kubelet ephemeral-storage overhead overrides when scheduling", Label("ephemeral-storage-kubelet-overhead"), func() {
		// SystemDisk is 60Gi -> without kubelet overrides allocatable would be 53Gi (60Gi - 6Gi - 1Gi).
		// With evictionHard nodefs.available=25% (15Gi), kubeReserved=4Gi, systemReserved=1Gi,
		// expected allocatable is 60Gi - 15Gi - 4Gi - 1Gi = 40Gi.
		configureEphemeralStoragePool("ephemeral-kubelet-overhead", 60)
		nodeClass.Spec.Kubelet = &v1alpha1.KubeletConfiguration{
			EvictionHard: map[string]string{
				"nodefs.available": "25%",
			},
			KubeReserved: map[corev1.ResourceName]string{
				corev1.ResourceEphemeralStorage: "4Gi",
			},
			SystemReserved: map[corev1.ResourceName]string{
				corev1.ResourceEphemeralStorage: "1Gi",
			},
		}

		// Phase 1: 45Gi fits default 53Gi allocatable, but exceeds the 40Gi kubelet-overridden allocatable.
		oversizedPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "scale-test-ephemeral-kubelet-oversized",
				Namespace: "default",
				Labels: map[string]string{
					"app": "scale-test-ephemeral-kubelet-oversized",
				},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "pause",
						Image: "registry-cn-hangzhou.ack.aliyuncs.com/acs/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:              resource.MustParse("250m"),
								corev1.ResourceMemory:           resource.MustParse("256Mi"),
								corev1.ResourceEphemeralStorage: resource.MustParse("45Gi"),
							},
						},
					},
				},
				NodeSelector: map[string]string{
					karpv1.NodePoolLabelKey: nodePool.Name,
				},
			},
		}

		By("creating NodeClass with kubelet ephemeral-storage overhead, NodePool, and 45Gi pod")
		env.ExpectCreated(nodeClass, nodePool, oversizedPod)

		By("waiting for ECSNodeClass Ready condition to be True")
		Eventually(func(g Gomega) {
			nc := &v1alpha1.ECSNodeClass{}
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(nodeClass), nc)).To(Succeed())
			g.Expect(nc.StatusConditions().IsTrue(status.ConditionReady)).To(BeTrue(), "expected ECSNodeClass Ready condition to be True")
		}).WithTimeout(2 * time.Minute).WithPolling(3 * time.Second).Should(Succeed())

		By("verifying 45Gi pod is rejected and no NodeClaim is created")
		Consistently(func(g Gomega) {
			ncList := &karpv1.NodeClaimList{}
			g.Expect(env.Client.List(env.Context, ncList)).To(Succeed())
			g.Expect(ncList.Items).To(BeEmpty(), "expected no NodeClaim when 45Gi request exceeds kubelet-overridden 40Gi allocatable")

			currentPod := &corev1.Pod{}
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(oversizedPod), currentPod)).To(Succeed())
			g.Expect(currentPod.Status.Phase).To(Equal(corev1.PodPending))
		}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())

		By("deleting the 45Gi pod before testing a 35Gi pod that fits the 40Gi overridden allocatable")
		env.ExpectDeleted(oversizedPod)

		// Phase 2: 35Gi fits the 40Gi overridden allocatable -> triggers scale-up and advertises 40Gi on NodeClaim.
		fittingPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "scale-test-ephemeral-kubelet-fit",
				Namespace: "default",
				Labels: map[string]string{
					"app": "scale-test-ephemeral-kubelet-fit",
				},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "pause",
						Image: "registry-cn-hangzhou.ack.aliyuncs.com/acs/pause:3.9",
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:              resource.MustParse("250m"),
								corev1.ResourceMemory:           resource.MustParse("256Mi"),
								corev1.ResourceEphemeralStorage: resource.MustParse("35Gi"),
							},
						},
					},
				},
				NodeSelector: map[string]string{
					karpv1.NodePoolLabelKey: nodePool.Name,
				},
			},
		}

		By("creating 35Gi pod and verifying NodeClaim advertises 60Gi capacity and 40Gi allocatable")
		env.ExpectCreated(fittingPod)
		nodeClaims := env.EventuallyExpectCreatedNodeClaimCount("==", 1)
		Eventually(func(g Gomega) {
			nc := &karpv1.NodeClaim{}
			g.Expect(env.Client.Get(env.Context, client.ObjectKeyFromObject(nodeClaims[0]), nc)).To(Succeed())
			capStorage := nc.Status.Capacity[corev1.ResourceEphemeralStorage]
			allocStorage := nc.Status.Allocatable[corev1.ResourceEphemeralStorage]
			g.Expect(capStorage.Cmp(resource.MustParse("60Gi"))).To(Equal(0), "expected NodeClaim capacity=60Gi, got %s", capStorage.String())
			g.Expect(allocStorage.Cmp(resource.MustParse("40Gi"))).To(Equal(0), "expected NodeClaim allocatable=40Gi, got %s", allocStorage.String())
		}).WithTimeout(5 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())

		By("waiting for node to initialize and 35Gi pod to become healthy")
		env.EventuallyExpectCreatedNodeCount("==", 1)
		env.EventuallyExpectInitializedNodeCount("==", 1)
		env.EventuallyExpectHealthy(fittingPod)
	})
})
