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
	"testing"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/clients"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/operator/options"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instance"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instancetype"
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
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	coreapis "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpenterresources "sigs.k8s.io/karpenter/pkg/utils/resources"
)

type fakeECSClientForEphemeralStorage struct {
	clients.ECSClient
	zonesResp     *ecs.DescribeZonesResponse
	typesResp     *ecs.DescribeInstanceTypesResponse
	availableResp *ecs.DescribeAvailableResourceResponse
}

func (f *fakeECSClientForEphemeralStorage) DescribeZones(context.Context) (*ecs.DescribeZonesResponse, error) {
	return f.zonesResp, nil
}

func (f *fakeECSClientForEphemeralStorage) DescribeInstanceTypes(context.Context, []string) (*ecs.DescribeInstanceTypesResponse, error) {
	return f.typesResp, nil
}

func (f *fakeECSClientForEphemeralStorage) DescribeAvailableResource(context.Context, *ecs.DescribeAvailableResourceRequest) (*ecs.DescribeAvailableResourceResponse, error) {
	return f.availableResp, nil
}

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	karpenterGV := schema.GroupVersion{Group: "karpenter.sh", Version: "v1"}
	scheme.AddKnownTypes(karpenterGV,
		&coreapis.NodePool{},
		&coreapis.NodePoolList{},
		&coreapis.NodeClaim{},
		&coreapis.NodeClaimList{},
	)
	metav1.AddToGroupVersion(scheme, karpenterGV)
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	return scheme
}

func mustQuantityBytes(raw string) int64 {
	q := resource.MustParse(raw)
	return q.Value()
}

func ephemeralBytes(rl corev1.ResourceList) int64 {
	q := rl[corev1.ResourceEphemeralStorage]
	return q.Value()
}

func testInstanceTypeG7XLarge() *instancetype.InstanceType {
	return &instancetype.InstanceType{
		Name:         "ecs.g7.xlarge",
		Architecture: v1alpha1.ArchitectureAmd64,
		CPU:          resource.NewQuantity(4, resource.DecimalSI),
		Memory:       resource.NewQuantity(16*1024*1024*1024, resource.BinarySI),
		Zones: map[string]instancetype.ZoneInfo{
			"cn-hangzhou-i": {
				Available:          true,
				CapacityTypes:      []string{v1alpha1.CapacityTypeOnDemand},
				KnownCapacityTypes: []string{v1alpha1.CapacityTypeOnDemand},
			},
		},
	}
}

func TestEphemeralStorageCapacityAndOverhead(t *testing.T) {
	tests := []struct {
		name              string
		nodeClass         *v1alpha1.ECSNodeClass
		wantCapacity      string
		wantEviction      string
		wantKubeReserved  string
		wantSysReserved   string
		wantAllocatable   string
		fitRequests       []string
		unfitRequests     []string
		allowNoStoragePod bool
	}{
		{
			name:              "nil nodeClass uses default 40Gi systemDisk",
			nodeClass:         nil,
			wantCapacity:      "40Gi",
			wantEviction:      "4Gi",
			wantKubeReserved:  "1Gi",
			wantSysReserved:   "0",
			wantAllocatable:   "35Gi",
			fitRequests:       []string{"20Gi", "35Gi"},
			unfitRequests:     []string{"36Gi"},
			allowNoStoragePod: true,
		},
		{
			name: "unset systemDisk uses default 40Gi",
			nodeClass: &v1alpha1.ECSNodeClass{
				Spec: v1alpha1.ECSNodeClassSpec{},
			},
			wantCapacity:      "40Gi",
			wantEviction:      "4Gi",
			wantKubeReserved:  "1Gi",
			wantSysReserved:   "0",
			wantAllocatable:   "35Gi",
			fitRequests:       []string{"20Gi", "35Gi"},
			unfitRequests:     []string{"36Gi"},
			allowNoStoragePod: true,
		},
		{
			name: "100Gi systemDisk matches issue #19 scenario",
			nodeClass: &v1alpha1.ECSNodeClass{
				Spec: v1alpha1.ECSNodeClassSpec{
					SystemDisk: &v1alpha1.SystemDiskSpec{
						Category: "cloud_essd",
						Size:     lo.ToPtr(int32(100)),
					},
				},
			},
			wantCapacity:      "100Gi",
			wantEviction:      "10Gi",
			wantKubeReserved:  "1Gi",
			wantSysReserved:   "0",
			wantAllocatable:   "89Gi",
			fitRequests:       []string{"20Gi", "89Gi"},
			unfitRequests:     []string{"90Gi"},
			allowNoStoragePod: true,
		},
		{
			name: "dataDisks are not summed into ephemeral-storage capacity",
			nodeClass: &v1alpha1.ECSNodeClass{
				Spec: v1alpha1.ECSNodeClassSpec{
					SystemDisk: &v1alpha1.SystemDiskSpec{
						Category: "cloud_essd",
						Size:     lo.ToPtr(int32(40)),
					},
					DataDisks: []v1alpha1.DataDiskSpec{
						{Category: "cloud_essd", Size: 200},
					},
				},
			},
			wantCapacity:      "40Gi",
			wantEviction:      "4Gi",
			wantKubeReserved:  "1Gi",
			wantSysReserved:   "0",
			wantAllocatable:   "35Gi",
			fitRequests:       []string{"20Gi"},
			unfitRequests:     []string{"50Gi"},
			allowNoStoragePod: true,
		},
		{
			name: "kubelet evictionHard percentage override",
			nodeClass: &v1alpha1.ECSNodeClass{
				Spec: v1alpha1.ECSNodeClassSpec{
					SystemDisk: &v1alpha1.SystemDiskSpec{
						Category: "cloud_essd",
						Size:     lo.ToPtr(int32(100)),
					},
					Kubelet: &v1alpha1.KubeletConfiguration{
						EvictionHard: map[string]string{
							"nodefs.available":  "15%",
							"nodefs.inodesFree": "5%",
						},
					},
				},
			},
			wantCapacity:      "100Gi",
			wantEviction:      "15Gi",
			wantKubeReserved:  "1Gi",
			wantSysReserved:   "0",
			wantAllocatable:   "84Gi",
			fitRequests:       []string{"84Gi"},
			unfitRequests:     []string{"85Gi"},
			allowNoStoragePod: true,
		},
		{
			name: "kubelet evictionHard 100% disables eviction threshold",
			nodeClass: &v1alpha1.ECSNodeClass{
				Spec: v1alpha1.ECSNodeClassSpec{
					SystemDisk: &v1alpha1.SystemDiskSpec{
						Category: "cloud_essd",
						Size:     lo.ToPtr(int32(100)),
					},
					Kubelet: &v1alpha1.KubeletConfiguration{
						EvictionHard: map[string]string{
							"nodefs.available": "100%",
						},
					},
				},
			},
			wantCapacity:      "100Gi",
			wantEviction:      "0",
			wantKubeReserved:  "1Gi",
			wantSysReserved:   "0",
			wantAllocatable:   "99Gi",
			fitRequests:       []string{"99Gi"},
			unfitRequests:     []string{"100Gi"},
			allowNoStoragePod: true,
		},
		{
			name: "kubelet evictionHard quantity and kube/system reserved overrides",
			nodeClass: &v1alpha1.ECSNodeClass{
				Spec: v1alpha1.ECSNodeClassSpec{
					SystemDisk: &v1alpha1.SystemDiskSpec{
						Category: "cloud_essd",
						Size:     lo.ToPtr(int32(100)),
					},
					Kubelet: &v1alpha1.KubeletConfiguration{
						EvictionHard: map[string]string{
							"nodefs.available": "12Gi",
						},
						EvictionSoft: map[string]string{
							"nodefs.available": "18Gi",
						},
						KubeReserved: map[corev1.ResourceName]string{
							corev1.ResourceEphemeralStorage: "2Gi",
						},
						SystemReserved: map[corev1.ResourceName]string{
							corev1.ResourceEphemeralStorage: "3Gi",
						},
					},
				},
			},
			wantCapacity:      "100Gi",
			wantEviction:      "18Gi",
			wantKubeReserved:  "2Gi",
			wantSysReserved:   "3Gi",
			wantAllocatable:   "77Gi",
			fitRequests:       []string{"77Gi"},
			unfitRequests:     []string{"78Gi"},
			allowNoStoragePod: true,
		},
		{
			name: "overhead exceeding systemDisk is clamped so allocatable stays non-negative",
			nodeClass: &v1alpha1.ECSNodeClass{
				Spec: v1alpha1.ECSNodeClassSpec{
					SystemDisk: &v1alpha1.SystemDiskSpec{
						Category: "cloud_essd",
						Size:     lo.ToPtr(int32(20)),
					},
					Kubelet: &v1alpha1.KubeletConfiguration{
						EvictionHard: map[string]string{
							"nodefs.available": "25Gi",
						},
					},
				},
			},
			wantCapacity:      "20Gi",
			wantEviction:      "20Gi",
			wantKubeReserved:  "0",
			wantSysReserved:   "0",
			wantAllocatable:   "0",
			unfitRequests:     []string{"1Gi"},
			allowNoStoragePod: true,
		},
		{
			name: "invalid kubelet strings are ignored without panic",
			nodeClass: &v1alpha1.ECSNodeClass{
				Spec: v1alpha1.ECSNodeClassSpec{
					SystemDisk: &v1alpha1.SystemDiskSpec{
						Category: "cloud_essd",
						Size:     lo.ToPtr(int32(50)),
					},
					Kubelet: &v1alpha1.KubeletConfiguration{
						EvictionHard: map[string]string{
							"nodefs.available": "150%",
						},
						KubeReserved: map[corev1.ResourceName]string{
							corev1.ResourceEphemeralStorage: "not-a-quantity",
						},
						SystemReserved: map[corev1.ResourceName]string{
							corev1.ResourceEphemeralStorage: "-5Gi",
						},
					},
				},
			},
			wantCapacity:      "50Gi",
			wantEviction:      "5Gi",
			wantKubeReserved:  "1Gi",
			wantSysReserved:   "0",
			wantAllocatable:   "44Gi",
			fitRequests:       []string{"44Gi"},
			unfitRequests:     []string{"45Gi"},
			allowNoStoragePod: true,
		},
	}

	cp := &CloudProvider{}
	it := testInstanceTypeG7XLarge()
	ctx := context.Background()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capacity, overhead, err := cp.calculateCapacityAndOverhead(ctx, it, tt.nodeClass)
			require.NoError(t, err)
			require.NotNil(t, overhead)

			assert.Equal(t, mustQuantityBytes(tt.wantCapacity), ephemeralBytes(capacity), "capacity")
			assert.Equal(t, mustQuantityBytes(tt.wantEviction), ephemeralBytes(overhead.EvictionThreshold), "evictionThreshold")
			assert.Equal(t, mustQuantityBytes(tt.wantKubeReserved), ephemeralBytes(overhead.KubeReserved), "kubeReserved")
			assert.Equal(t, mustQuantityBytes(tt.wantSysReserved), ephemeralBytes(overhead.SystemReserved), "systemReserved")

			_, allocatable, err := cp.calculateCapacityAndAllocatable(ctx, it, tt.nodeClass)
			require.NoError(t, err)
			assert.Equal(t, mustQuantityBytes(tt.wantAllocatable), ephemeralBytes(allocatable), "allocatable")

			for _, req := range tt.fitRequests {
				podReq := corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("1"),
					corev1.ResourceMemory:           resource.MustParse("1Gi"),
					corev1.ResourceEphemeralStorage: resource.MustParse(req),
				}
				assert.True(t, karpenterresources.Fits(podReq, allocatable), "expected request %s to fit allocatable %s", req, allocatable.StorageEphemeral().String())
			}
			for _, req := range tt.unfitRequests {
				podReq := corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("1"),
					corev1.ResourceMemory:           resource.MustParse("1Gi"),
					corev1.ResourceEphemeralStorage: resource.MustParse(req),
				}
				assert.False(t, karpenterresources.Fits(podReq, allocatable), "expected request %s NOT to fit allocatable %s", req, allocatable.StorageEphemeral().String())
			}
			if tt.allowNoStoragePod {
				podReq := corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				}
				assert.True(t, karpenterresources.Fits(podReq, allocatable), "pod without ephemeral-storage request should still fit")
			}
		})
	}
}

func TestGetInstanceTypesAdvertisesEphemeralStorage(t *testing.T) {
	scheme := newTestScheme(t)

	nodeClass := &v1alpha1.ECSNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: v1alpha1.ECSNodeClassSpec{
			ClusterID: "c-test",
			SystemDisk: &v1alpha1.SystemDiskSpec{
				Category: "cloud_essd",
				Size:     lo.ToPtr(int32(100)),
			},
		},
		Status: v1alpha1.ECSNodeClassStatus{
			Ready: true,
			VSwitches: []v1alpha1.VSwitch{
				{ID: "vsw-1", Zone: "cn-hangzhou-i", ZoneID: "cn-hangzhou-i"},
			},
		},
	}
	nodeClass.StatusConditions().SetTrue(status.ConditionReady)

	nodePool := &coreapis.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: coreapis.NodePoolSpec{
			Template: coreapis.NodeClaimTemplate{
				Spec: coreapis.NodeClaimTemplateSpec{
					NodeClassRef: &coreapis.NodeClassReference{
						Group: "karpenter.alibabacloud.com",
						Kind:  "ECSNodeClass",
						Name:  nodeClass.Name,
					},
				},
			},
		},
	}

	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nodeClass, nodePool).Build()
	fakeECS := &fakeECSClientForEphemeralStorage{
		zonesResp: &ecs.DescribeZonesResponse{
			Body: &ecs.DescribeZonesResponseBody{
				Zones: &ecs.DescribeZonesResponseBodyZones{
					Zone: []*ecs.DescribeZonesResponseBodyZonesZone{
						{ZoneId: tea.String("cn-hangzhou-i")},
					},
				},
			},
		},
		typesResp: &ecs.DescribeInstanceTypesResponse{
			Body: &ecs.DescribeInstanceTypesResponseBody{
				InstanceTypes: &ecs.DescribeInstanceTypesResponseBodyInstanceTypes{
					InstanceType: []*ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
						{
							InstanceTypeId:  tea.String("ecs.g7.xlarge"),
							CpuCoreCount:    tea.Int32(4),
							MemorySize:      tea.Float32(16),
							CpuArchitecture: tea.String("X86"),
						},
					},
				},
			},
		},
		availableResp: &ecs.DescribeAvailableResourceResponse{
			Body: &ecs.DescribeAvailableResourceResponseBody{
				AvailableZones: &ecs.DescribeAvailableResourceResponseBodyAvailableZones{
					AvailableZone: []*ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZone{
						{
							ZoneId: tea.String("cn-hangzhou-i"),
							AvailableResources: &ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResources{
								AvailableResource: []*ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResourcesAvailableResource{
									{
										Type: tea.String("InstanceType"),
										SupportedResources: &ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResourcesAvailableResourceSupportedResources{
											SupportedResource: []*ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResourcesAvailableResourceSupportedResourcesSupportedResource{
												{
													Value:          tea.String("ecs.g7.xlarge"),
													StatusCategory: tea.String("WithStock"),
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	itProvider := instancetype.NewProvider("cn-hangzhou", fakeECS)
	cp := &CloudProvider{
		kubeClient:           kubeClient,
		instanceTypeProvider: itProvider,
	}

	opts := options.New()
	opts.Region = "cn-hangzhou"
	ctx := opts.ToContext(context.Background())

	its, err := cp.GetInstanceTypes(ctx, nodePool)
	require.NoError(t, err)
	require.Len(t, its, 1)

	it := its[0]
	assert.Equal(t, mustQuantityBytes("100Gi"), ephemeralBytes(it.Capacity))
	assert.Equal(t, mustQuantityBytes("89Gi"), ephemeralBytes(it.Allocatable()))

	// Issue #19 regression check: a pod requesting 20Gi ephemeral-storage must fit.
	podReq := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse("1"),
		corev1.ResourceMemory:           resource.MustParse("2Gi"),
		corev1.ResourceEphemeralStorage: resource.MustParse("20Gi"),
	}
	assert.True(t, karpenterresources.Fits(podReq, it.Allocatable()))
}

func TestConvertInstanceToNodeClaimIncludesEphemeralStorage(t *testing.T) {
	cp := &CloudProvider{}
	inst := &instance.Instance{
		InstanceID:   "i-ephemeral",
		Region:       "cn-hangzhou",
		Zone:         "cn-hangzhou-i",
		InstanceType: "ecs.g7.xlarge",
		CapacityType: v1alpha1.CapacityTypeOnDemand,
		Tags:         map[string]string{v1alpha1.TagNodePool: "default"},
	}
	nodeClass := &v1alpha1.ECSNodeClass{
		Spec: v1alpha1.ECSNodeClassSpec{
			SystemDisk: &v1alpha1.SystemDiskSpec{
				Category: "cloud_essd",
				Size:     lo.ToPtr(int32(100)),
			},
		},
	}
	it := testInstanceTypeG7XLarge()

	nc := cp.convertInstanceToNodeClaim(context.Background(), inst, &coreapis.NodeClaim{}, []*instancetype.InstanceType{it}, nodeClass)
	assert.Equal(t, mustQuantityBytes("100Gi"), ephemeralBytes(nc.Status.Capacity))
	assert.Equal(t, mustQuantityBytes("89Gi"), ephemeralBytes(nc.Status.Allocatable))
}

func TestResolveNodeClassFromInstance(t *testing.T) {
	scheme := newTestScheme(t)
	nodeClass := &v1alpha1.ECSNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "custom-nc"},
		Spec: v1alpha1.ECSNodeClassSpec{
			SystemDisk: &v1alpha1.SystemDiskSpec{
				Category: "cloud_essd",
				Size:     lo.ToPtr(int32(80)),
			},
		},
	}
	nodePool := &coreapis.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "custom-pool"},
		Spec: coreapis.NodePoolSpec{
			Template: coreapis.NodeClaimTemplate{
				Spec: coreapis.NodeClaimTemplateSpec{
					NodeClassRef: &coreapis.NodeClassReference{
						Group: "karpenter.alibabacloud.com",
						Kind:  "ECSNodeClass",
						Name:  "custom-nc",
					},
				},
			},
		},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nodeClass, nodePool).Build()
	cp := &CloudProvider{kubeClient: kubeClient}

	resolved := cp.resolveNodeClassFromInstance(context.Background(), &instance.Instance{
		Tags: map[string]string{v1alpha1.TagNodePool: "custom-pool"},
	})
	require.NotNil(t, resolved)
	assert.Equal(t, "custom-nc", resolved.Name)

	missing := cp.resolveNodeClassFromInstance(context.Background(), &instance.Instance{
		Tags: map[string]string{v1alpha1.TagNodePool: "missing-pool"},
	})
	assert.Nil(t, missing)
}
