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

package instancetype

import (
	"context"
	"errors"
	"testing"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
	ecs "github.com/alibabacloud-go/ecs-20140526/v5/client"
	"github.com/alibabacloud-go/tea/tea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Type aliases for the deeply-nested DescribeAvailableResource response types
type (
	invZone    = ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZone
	invRes     = ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResources
	invResItem = ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResourcesAvailableResource
	invSR      = ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResourcesAvailableResourceSupportedResources
	invSRItem  = ecs.DescribeAvailableResourceResponseBodyAvailableZonesAvailableZoneAvailableResourcesAvailableResourceSupportedResourcesSupportedResource
)

// MockECSClient is a mock implementation of ECSClient
type MockECSClient struct {
	mock.Mock
}

func (m *MockECSClient) RunInstances(ctx context.Context, request *ecs.RunInstancesRequest) (*ecs.RunInstancesResponse, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) DescribeInstances(ctx context.Context, request *ecs.DescribeInstancesRequest) (*ecs.DescribeInstancesResponse, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) DeleteInstances(ctx context.Context, request *ecs.DeleteInstancesRequest) (*ecs.DeleteInstancesResponse, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) TagResources(ctx context.Context, request *ecs.TagResourcesRequest) (*ecs.TagResourcesResponse, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) CreateLaunchTemplate(ctx context.Context, request *ecs.CreateLaunchTemplateRequest) (*ecs.CreateLaunchTemplateResponse, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) DescribeLaunchTemplates(ctx context.Context, request *ecs.DescribeLaunchTemplatesRequest) (*ecs.DescribeLaunchTemplatesResponse, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) DeleteLaunchTemplate(ctx context.Context, request *ecs.DeleteLaunchTemplateRequest) (*ecs.DeleteLaunchTemplateResponse, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) DescribeImages(ctx context.Context, imageIDs []string, filters map[string]string) ([]ecs.DescribeImagesResponseBodyImagesImage, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) DescribeSecurityGroups(ctx context.Context, id string, name string, tags map[string]string) (*ecs.DescribeSecurityGroupsResponse, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) DescribeCapacityReservations(ctx context.Context, id string, tags map[string]string) (*ecs.DescribeCapacityReservationsResponse, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) DescribePrice(ctx context.Context, request *ecs.DescribePriceRequest) (*ecs.DescribePriceResponse, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) DescribeSpotPriceHistory(ctx context.Context, request *ecs.DescribeSpotPriceHistoryRequest) (*ecs.DescribeSpotPriceHistoryResponse, error) {
	//TODO implement me
	panic("implement me")
}

func (m *MockECSClient) DescribeInstanceTypes(ctx context.Context, instanceTypes []string) (*ecs.DescribeInstanceTypesResponse, error) {
	args := m.Called(ctx, instanceTypes)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*ecs.DescribeInstanceTypesResponse), args.Error(1)
}

func (m *MockECSClient) DescribeZones(ctx context.Context) (*ecs.DescribeZonesResponse, error) {
	args := m.Called(ctx)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*ecs.DescribeZonesResponse), args.Error(1)
}

func (m *MockECSClient) DescribeAvailableResource(ctx context.Context, request *ecs.DescribeAvailableResourceRequest) (*ecs.DescribeAvailableResourceResponse, error) {
	args := m.Called(ctx, request)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*ecs.DescribeAvailableResourceResponse), args.Error(1)
}

func TestList(t *testing.T) {
	tests := []struct {
		name        string
		mockSetup   func(*MockECSClient)
		expectedLen int
		expectError bool
	}{
		{
			name: "successful list with multiple instance types",
			mockSetup: func(m *MockECSClient) {
				zoneId1 := "cn-hangzhou-h"
				zoneId2 := "cn-hangzhou-i"
				zonesResponse := &ecs.DescribeZonesResponse{
					Body: &ecs.DescribeZonesResponseBody{
						Zones: &ecs.DescribeZonesResponseBodyZones{
							Zone: []*ecs.DescribeZonesResponseBodyZonesZone{
								{ZoneId: &zoneId1},
								{ZoneId: &zoneId2},
							},
						},
					},
				}
				m.On("DescribeZones", mock.Anything).Return(zonesResponse, nil)
				// Inventory API returns error → optimistic fallback (all charge types available)
				m.On("DescribeAvailableResource", mock.Anything, mock.Anything).
					Return(nil, errors.New("not implemented")).Maybe()

				instanceTypeId1 := "ecs.g6.large"
				cpuCoreCount1 := int32(2)
				memorySize1 := float32(8.0)
				instanceTypeId2 := "ecs.c6.xlarge"
				cpuCoreCount2 := int32(4)
				memorySize2 := float32(8.0)
				cpuArchitecture1 := "X86"
				cpuArchitecture2 := "X86"
				instanceTypesResponse := &ecs.DescribeInstanceTypesResponse{
					Body: &ecs.DescribeInstanceTypesResponseBody{
						InstanceTypes: &ecs.DescribeInstanceTypesResponseBodyInstanceTypes{
							InstanceType: []*ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
								{
									InstanceTypeId:  &instanceTypeId1,
									CpuCoreCount:    &cpuCoreCount1,
									MemorySize:      &memorySize1,
									CpuArchitecture: &cpuArchitecture1,
								},
								{
									InstanceTypeId:  &instanceTypeId2,
									CpuCoreCount:    &cpuCoreCount2,
									MemorySize:      &memorySize2,
									CpuArchitecture: &cpuArchitecture2,
								},
							},
						},
					},
				}
				m.On("DescribeInstanceTypes", mock.Anything, mock.Anything).Return(instanceTypesResponse, nil)
			},
			expectedLen: 2,
		},
		{
			name: "zones API error",
			mockSetup: func(m *MockECSClient) {
				m.On("DescribeZones", mock.Anything).Return((*ecs.DescribeZonesResponse)(nil), errors.New("API error"))
			},
			expectError: true,
		},
		{
			name: "instance types API error",
			mockSetup: func(m *MockECSClient) {
				zoneId := "cn-hangzhou-h"
				zonesResponse := &ecs.DescribeZonesResponse{
					Body: &ecs.DescribeZonesResponseBody{
						Zones: &ecs.DescribeZonesResponseBodyZones{
							Zone: []*ecs.DescribeZonesResponseBodyZonesZone{
								{ZoneId: &zoneId},
							},
						},
					},
				}
				m.On("DescribeZones", mock.Anything).Return(zonesResponse, nil)
				// Inventory API error → optimistic fallback; this is fine since we're testing DescribeInstanceTypes error
				m.On("DescribeAvailableResource", mock.Anything, mock.Anything).
					Return(nil, errors.New("not implemented")).Maybe()
				m.On("DescribeInstanceTypes", mock.Anything, mock.Anything).Return((*ecs.DescribeInstanceTypesResponse)(nil), errors.New("API error"))
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := new(MockECSClient)
			tt.mockSetup(mockClient)

			provider := NewProvider("cn-hangzhou", mockClient)
			result, err := provider.List(context.Background())

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Len(t, result, tt.expectedLen)
			}

			mockClient.AssertExpectations(t)
		})
	}
}

func TestGet(t *testing.T) {
	tests := []struct {
		name             string
		instanceTypeName string
		mockSetup        func(*MockECSClient)
		expectedName     string
		expectError      bool
	}{
		{
			name:             "successful get",
			instanceTypeName: "ecs.g6.large",
			mockSetup: func(m *MockECSClient) {
				zoneId := "cn-hangzhou-h"
				zonesResponse := &ecs.DescribeZonesResponse{
					Body: &ecs.DescribeZonesResponseBody{
						Zones: &ecs.DescribeZonesResponseBodyZones{
							Zone: []*ecs.DescribeZonesResponseBodyZonesZone{
								{ZoneId: &zoneId},
							},
						},
					},
				}
				m.On("DescribeZones", mock.Anything).Return(zonesResponse, nil)

				instanceTypeId := "ecs.g6.large"
				cpuCoreCount := int32(2)
				memorySize := float32(8.0)
				cpuArchitecture := "X86"
				instanceTypesResponse := &ecs.DescribeInstanceTypesResponse{
					Body: &ecs.DescribeInstanceTypesResponseBody{
						InstanceTypes: &ecs.DescribeInstanceTypesResponseBodyInstanceTypes{
							InstanceType: []*ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
								{
									InstanceTypeId:  &instanceTypeId,
									CpuCoreCount:    &cpuCoreCount,
									MemorySize:      &memorySize,
									CpuArchitecture: &cpuArchitecture,
								},
							},
						},
					},
				}
				m.On("DescribeInstanceTypes", mock.Anything, []string{"ecs.g6.large"}).Return(instanceTypesResponse, nil)
			},
			expectedName: "ecs.g6.large",
		},
		{
			name:             "instance type not found",
			instanceTypeName: "ecs.notfound.large",
			mockSetup: func(m *MockECSClient) {
				zoneId := "cn-hangzhou-h"
				zonesResponse := &ecs.DescribeZonesResponse{
					Body: &ecs.DescribeZonesResponseBody{
						Zones: &ecs.DescribeZonesResponseBodyZones{
							Zone: []*ecs.DescribeZonesResponseBodyZonesZone{
								{ZoneId: &zoneId},
							},
						},
					},
				}
				m.On("DescribeZones", mock.Anything).Return(zonesResponse, nil)

				instanceTypesResponse := &ecs.DescribeInstanceTypesResponse{
					Body: &ecs.DescribeInstanceTypesResponseBody{
						InstanceTypes: &ecs.DescribeInstanceTypesResponseBodyInstanceTypes{
							InstanceType: []*ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{},
						},
					},
				}
				m.On("DescribeInstanceTypes", mock.Anything, []string{"ecs.notfound.large"}).Return(instanceTypesResponse, nil)
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := new(MockECSClient)
			tt.mockSetup(mockClient)

			provider := NewProvider("cn-hangzhou", mockClient)
			result, err := provider.Get(context.Background(), tt.instanceTypeName)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedName, result.Name)
			}

			mockClient.AssertExpectations(t)
		})
	}
}

func TestInstanceTypeLabels(t *testing.T) {
	tests := []struct {
		name         string
		instanceType string
		expected     map[string]string
	}{
		{
			name:         "standard instance type",
			instanceType: "ecs.g7.xlarge",
			expected: map[string]string{
				v1alpha1.LabelInstanceFamily:          "g7",
				v1alpha1.LabelInstanceFamilyCanonical: "g7",
				v1alpha1.LabelInstanceCategory:        "g",
				v1alpha1.LabelInstanceGeneration:      "7",
				v1alpha1.LabelInstanceSize:            "xlarge",
				v1alpha1.LabelInstanceSizeCanonical:   "xlarge",
			},
		},
		{
			name:         "gpu instance type",
			instanceType: "ecs.gn7i-c8g1.2xlarge",
			expected: map[string]string{
				v1alpha1.LabelInstanceFamily:          "gn7i-c8g1",
				v1alpha1.LabelInstanceFamilyCanonical: "gn7i-c8g1",
				v1alpha1.LabelInstanceCategory:        "gn",
				v1alpha1.LabelInstanceGeneration:      "7",
				v1alpha1.LabelInstanceSize:            "2xlarge",
				v1alpha1.LabelInstanceSizeCanonical:   "2xlarge",
			},
		},
		{
			name:         "empty instance type",
			instanceType: "ecs.",
			expected:     map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, InstanceTypeLabels(tt.instanceType))
		})
	}
}

func TestResolvedLabels(t *testing.T) {
	cpu := resource.NewQuantity(4, resource.DecimalSI)
	mem := resource.NewQuantity(16*1024*1024*1024, resource.BinarySI)
	gpuCount := resource.NewQuantity(1, resource.DecimalSI)
	gpuMem := resource.NewQuantity(14, resource.DecimalSI)
	unknownGPUMem := resource.NewQuantity(0, resource.DecimalSI)

	tests := []struct {
		name     string
		it       *InstanceType
		expected map[string]string
	}{
		{
			name: "standard instance type",
			it:   &InstanceType{Name: "ecs.g7.xlarge", CPU: cpu, Memory: mem},
			expected: map[string]string{
				v1alpha1.LabelInstanceFamily:          "g7",
				v1alpha1.LabelInstanceFamilyCanonical: "g7",
				v1alpha1.LabelInstanceCategory:        "g",
				v1alpha1.LabelInstanceGeneration:      "7",
				v1alpha1.LabelInstanceSize:            "xlarge",
				v1alpha1.LabelInstanceSizeCanonical:   "xlarge",
				v1alpha1.LabelInstanceCPU:             "4",
				v1alpha1.LabelInstanceMemory:          "16384",
			},
		},
		{
			name: "gpu instance type",
			it: &InstanceType{
				Name:   "ecs.gn7i-c8g1.2xlarge",
				CPU:    cpu,
				Memory: mem,
				GPU:    &GPU{Count: gpuCount, Model: "Tesla T4", Memory: gpuMem},
			},
			expected: map[string]string{
				v1alpha1.LabelInstanceFamily:          "gn7i-c8g1",
				v1alpha1.LabelInstanceFamilyCanonical: "gn7i-c8g1",
				v1alpha1.LabelInstanceCategory:        "gn",
				v1alpha1.LabelInstanceGeneration:      "7",
				v1alpha1.LabelInstanceSize:            "2xlarge",
				v1alpha1.LabelInstanceSizeCanonical:   "2xlarge",
				v1alpha1.LabelInstanceCPU:             "4",
				v1alpha1.LabelInstanceMemory:          "16384",
				v1alpha1.LabelInstanceGPUName:         "tesla-t4",
				v1alpha1.LabelInstanceGPUManufacturer: "nvidia",
				v1alpha1.LabelInstanceGPUCount:        "1",
				v1alpha1.LabelInstanceGPUMemory:       "14",
			},
		},
		{
			name: "unknown gpu memory is omitted",
			it: &InstanceType{
				Name: "ecs.gn7i-c8g1.2xlarge",
				GPU:  &GPU{Count: gpuCount, Model: "Tesla T4", Memory: unknownGPUMem},
			},
			expected: map[string]string{
				v1alpha1.LabelInstanceFamily:          "gn7i-c8g1",
				v1alpha1.LabelInstanceFamilyCanonical: "gn7i-c8g1",
				v1alpha1.LabelInstanceCategory:        "gn",
				v1alpha1.LabelInstanceGeneration:      "7",
				v1alpha1.LabelInstanceSize:            "2xlarge",
				v1alpha1.LabelInstanceSizeCanonical:   "2xlarge",
				v1alpha1.LabelInstanceGPUName:         "tesla-t4",
				v1alpha1.LabelInstanceGPUManufacturer: "nvidia",
				v1alpha1.LabelInstanceGPUCount:        "1",
			},
		},
		{
			name:     "nil instance type",
			it:       nil,
			expected: map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, ResolvedLabels(tt.it))
		})
	}
}

func TestFilter(t *testing.T) {
	instanceTypes := []*InstanceType{
		{
			Name:         "ecs.g6.large",
			Architecture: "X86",
			CPU:          resource.NewQuantity(2, resource.DecimalSI),
			Memory:       resource.NewQuantity(8*1024*1024*1024, resource.BinarySI),
			Zones: map[string]ZoneInfo{
				"cn-hangzhou-h": {Available: true},
			},
		},
		{
			Name:         "ecs.c6.xlarge",
			Architecture: "X86",
			CPU:          resource.NewQuantity(4, resource.DecimalSI),
			Memory:       resource.NewQuantity(8*1024*1024*1024, resource.BinarySI),
			Zones: map[string]ZoneInfo{
				"cn-hangzhou-i": {Available: true},
			},
		},
	}

	tests := []struct {
		name         string
		requirements []InstanceTypeRequirement
		expectedLen  int
	}{
		{
			name: "filter by instance type",
			requirements: []InstanceTypeRequirement{
				{
					Key:      "node.kubernetes.io/instance-type",
					Operator: InstanceTypeOperatorIn,
					Values:   []string{"ecs.g6.large"},
				},
			},
			expectedLen: 1,
		},
		{
			name: "filter by zone",
			requirements: []InstanceTypeRequirement{
				{
					Key:      "topology.kubernetes.io/zone",
					Operator: InstanceTypeOperatorIn,
					Values:   []string{"cn-hangzhou-h"},
				},
			},
			expectedLen: 1,
		},
		{
			name: "filter by AlibabaCloud instance category",
			requirements: []InstanceTypeRequirement{
				{
					Key:      v1alpha1.LabelInstanceCategory,
					Operator: InstanceTypeOperatorIn,
					Values:   []string{"g"},
				},
			},
			expectedLen: 1,
		},
		{
			name: "filter by legacy instance family",
			requirements: []InstanceTypeRequirement{
				{
					Key:      v1alpha1.LabelInstanceFamily,
					Operator: InstanceTypeOperatorIn,
					Values:   []string{"g6"},
				},
			},
			expectedLen: 1,
		},
		{
			name: "filter by canonical instance family",
			requirements: []InstanceTypeRequirement{
				{
					Key:      v1alpha1.LabelInstanceFamilyCanonical,
					Operator: InstanceTypeOperatorIn,
					Values:   []string{"g6"},
				},
			},
			expectedLen: 1,
		},
		{
			name: "filter by legacy instance size",
			requirements: []InstanceTypeRequirement{
				{
					Key:      v1alpha1.LabelInstanceSize,
					Operator: InstanceTypeOperatorIn,
					Values:   []string{"xlarge"},
				},
			},
			expectedLen: 1,
		},
		{
			name: "filter by canonical instance size",
			requirements: []InstanceTypeRequirement{
				{
					Key:      v1alpha1.LabelInstanceSizeCanonical,
					Operator: InstanceTypeOperatorIn,
					Values:   []string{"xlarge"},
				},
			},
			expectedLen: 1,
		},
		{
			name: "filter by AlibabaCloud instance cpu",
			requirements: []InstanceTypeRequirement{
				{
					Key:      v1alpha1.LabelInstanceCPU,
					Operator: InstanceTypeOperatorIn,
					Values:   []string{"4"},
				},
			},
			expectedLen: 1,
		},
		{
			name: "filter by spot capacity type",
			requirements: []InstanceTypeRequirement{
				{
					Key:      v1alpha1.LabelCapacityType,
					Operator: InstanceTypeOperatorIn,
					Values:   []string{v1alpha1.CapacityTypeSpot},
				},
			},
			expectedLen: 2,
		},
		{
			name:         "no filter",
			requirements: []InstanceTypeRequirement{},
			expectedLen:  2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := NewProvider("cn-hangzhou", new(MockECSClient))
			result := provider.Filter(context.Background(), instanceTypes, tt.requirements)
			assert.Len(t, result, tt.expectedLen)
		})
	}
}

func TestSort(t *testing.T) {
	instanceTypes := []*InstanceType{
		{
			Name:   "ecs.c6.xlarge",
			CPU:    resource.NewQuantity(4, resource.DecimalSI),
			Memory: resource.NewQuantity(8*1024*1024*1024, resource.BinarySI),
		},
		{
			Name:   "ecs.g6.large",
			CPU:    resource.NewQuantity(2, resource.DecimalSI),
			Memory: resource.NewQuantity(8*1024*1024*1024, resource.BinarySI),
		},
	}

	provider := NewProvider("cn-hangzhou", new(MockECSClient))
	result := provider.Sort(instanceTypes)

	assert.Len(t, result, 2)
	assert.Equal(t, "ecs.g6.large", result[0].Name)
	assert.Equal(t, "ecs.c6.xlarge", result[1].Name)
}

func TestClearCache(t *testing.T) {
	provider := NewProvider("cn-hangzhou", new(MockECSClient))

	// Add something to cache
	provider.setCachedValue("test-key", "test-value", cacheTTLInstanceTypes)

	// Verify it's in cache
	value, exists := provider.getCachedValue("test-key")
	assert.True(t, exists)
	assert.Equal(t, "test-value", value)

	// Clear cache
	provider.ClearCache()

	// Verify cache is cleared
	_, exists = provider.getCachedValue("test-key")
	assert.False(t, exists)
}

func TestGPUModelNormalizesKubernetesLabelValue(t *testing.T) {
	gpuCount := resource.MustParse("1")
	gpuMemory := resource.MustParse("16")

	result := gpuModel(&InstanceType{
		GPU: &GPU{
			Count:  &gpuCount,
			Model:  "NVIDIA V100",
			Memory: &gpuMemory,
		},
	})

	assert.Equal(t, "nvidia-v100", result)
}

func TestCalculateGPUMemory(t *testing.T) {
	tests := []struct {
		name            string
		ecsInstanceType *ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType
		expectedMemory  int64 // in GiB
		expectNil       bool
	}{
		{
			name: "no GPU",
			ecsInstanceType: func() *ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType {
				gpuAmount := int32(0)
				return &ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
					GPUAmount: &gpuAmount,
				}
			}(),
			expectNil: true,
		},
		{
			name: "GPU instance from GPUInstanceTypes map (gn7e with single H100)",
			ecsInstanceType: func() *ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType {
				instanceTypeId := "ecs.gn7e-c16g1.4xlarge"
				instanceTypeFamily := "ecs.gn7e"
				gpuAmount := int32(1)
				gpuSpec := "H100"
				return &ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
					InstanceTypeId:     &instanceTypeId,
					InstanceTypeFamily: &instanceTypeFamily,
					GPUAmount:          &gpuAmount,
					GPUSpec:            &gpuSpec,
				}
			}(),
			// 81251 MiB per GPU -> floor(81251/1024) = 79 GiB
			expectedMemory: 79,
		},
		{
			name: "GPU instance from GPUInstanceTypeFamily map (gn6i with T4)",
			ecsInstanceType: func() *ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType {
				instanceTypeId := "ecs.gn6i-c4g1.xlarge"
				instanceTypeFamily := "ecs.gn6i"
				gpuAmount := int32(1)
				gpuSpec := "T4"
				return &ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
					InstanceTypeId:     &instanceTypeId,
					InstanceTypeFamily: &instanceTypeFamily,
					GPUAmount:          &gpuAmount,
					GPUSpec:            &gpuSpec,
				}
			}(),
			// 15109 MiB per GPU * 1 GPU -> floor(15109/1024) = 14 GiB
			expectedMemory: 14,
		},
		{
			name: "GPU instance with multiple GPUs from GPUInstanceTypeFamily (gn7 with 4x A100)",
			ecsInstanceType: func() *ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType {
				instanceTypeId := "ecs.gn7-c13g1.13xlarge"
				instanceTypeFamily := "ecs.gn7"
				gpuAmount := int32(4)
				gpuSpec := "A100"
				return &ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
					InstanceTypeId:     &instanceTypeId,
					InstanceTypeFamily: &instanceTypeFamily,
					GPUAmount:          &gpuAmount,
					GPUSpec:            &gpuSpec,
				}
			}(),
			// 40537 MiB per GPU * 4 GPUs = 162148 MiB -> floor(162148/1024) = 158 GiB
			expectedMemory: 158,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CalculateGPUMemory(tt.ecsInstanceType)

			if tt.expectNil {
				assert.Nil(t, result)
			} else {
				assert.NotNil(t, result)
				assert.Equal(t, tt.expectedMemory, result.Value())
			}
		})
	}
}

func TestConvertECSInstanceTypeWithGPU(t *testing.T) {
	tests := []struct {
		name            string
		ecsInstanceType *ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType
		expectGPU       bool
		expectedGPUMem  int64 // in GiB
	}{
		{
			name: "instance without GPU",
			ecsInstanceType: func() *ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType {
				instanceTypeId := "ecs.g6.large"
				cpuCoreCount := int32(2)
				memorySize := float32(8.0)
				gpuAmount := int32(0)
				cpuArchitecture := "X86"
				return &ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
					InstanceTypeId:  &instanceTypeId,
					CpuCoreCount:    &cpuCoreCount,
					MemorySize:      &memorySize,
					GPUAmount:       &gpuAmount,
					CpuArchitecture: &cpuArchitecture,
				}
			}(),
			expectGPU: false,
		},
		{
			name: "GPU instance with gn6i (T4)",
			ecsInstanceType: func() *ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType {
				instanceTypeId := "ecs.gn6i-c4g1.xlarge"
				instanceTypeFamily := "ecs.gn6i"
				cpuCoreCount := int32(4)
				memorySize := float32(16.0)
				gpuAmount := int32(1)
				gpuSpec := "Tesla T4"
				cpuArchitecture := "X86"
				return &ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
					InstanceTypeId:     &instanceTypeId,
					InstanceTypeFamily: &instanceTypeFamily,
					CpuCoreCount:       &cpuCoreCount,
					MemorySize:         &memorySize,
					GPUAmount:          &gpuAmount,
					GPUSpec:            &gpuSpec,
					CpuArchitecture:    &cpuArchitecture,
				}
			}(),
			expectGPU:      true,
			expectedGPUMem: 14, // 15109 MiB -> floor(15109/1024) = 14 GiB
		},
		{
			name: "GPU instance with multiple A100s (gn7)",
			ecsInstanceType: func() *ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType {
				instanceTypeId := "ecs.gn7-c13g1.13xlarge"
				instanceTypeFamily := "ecs.gn7"
				cpuCoreCount := int32(48)
				memorySize := float32(192.0)
				gpuAmount := int32(4)
				gpuSpec := "Tesla A100"
				cpuArchitecture := "X86"
				return &ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
					InstanceTypeId:     &instanceTypeId,
					InstanceTypeFamily: &instanceTypeFamily,
					CpuCoreCount:       &cpuCoreCount,
					MemorySize:         &memorySize,
					GPUAmount:          &gpuAmount,
					GPUSpec:            &gpuSpec,
					CpuArchitecture:    &cpuArchitecture,
				}
			}(),
			expectGPU:      true,
			expectedGPUMem: 158, // 40537 * 4 = 162148 MiB -> floor(162148/1024) = 158 GiB
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := NewProvider("cn-hangzhou", new(MockECSClient))
			zones := map[string]ZoneInfo{
				"cn-hangzhou-h": {Available: true},
			}

			result := provider.convertECSInstanceType(tt.ecsInstanceType, zones)

			assert.Equal(t, *tt.ecsInstanceType.InstanceTypeId, result.Name)
			assert.NotNil(t, result.CPU)
			assert.NotNil(t, result.Memory)

			if tt.expectGPU {
				assert.NotNil(t, result.GPU)
				assert.NotNil(t, result.GPU.Memory)
				assert.Equal(t, int64(*tt.ecsInstanceType.GPUAmount), result.GPU.Count.Value())
				assert.Equal(t, tt.expectedGPUMem, result.GPU.Memory.Value())
				assert.Equal(t, *tt.ecsInstanceType.GPUSpec, result.GPU.Model)
			} else {
				assert.Nil(t, result.GPU)
			}
		})
	}
}

// TestConvertECSInstanceTypeArchitecture verifies that convertECSInstanceType maps
// the raw ECS DescribeInstanceTypes CpuArchitecture field onto the Kubernetes
// kubernetes.io/arch label value. This is the authoritative architecture source
// (DescribeInstances does NOT return CpuArchitecture), so it must be exercised
// against the real ECS response struct rather than inferred. Covers ARM64, the
// x86 aliases, casing variants, and the nil (missing) case.
func TestConvertECSInstanceTypeArchitecture(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	tests := []struct {
		name         string
		cpuArch      *string
		expectedArch string
	}{
		{name: "X86", cpuArch: strPtr("X86"), expectedArch: v1alpha1.ArchitectureAmd64},
		{name: "X86_64", cpuArch: strPtr("X86_64"), expectedArch: v1alpha1.ArchitectureAmd64},
		{name: "ARM64 (Yitian 710, e.g. g8y)", cpuArch: strPtr("ARM64"), expectedArch: v1alpha1.ArchitectureArm64},
		{name: "lowercase arm64", cpuArch: strPtr("arm64"), expectedArch: v1alpha1.ArchitectureArm64},
		{name: "aarch64 alias", cpuArch: strPtr("aarch64"), expectedArch: v1alpha1.ArchitectureArm64},
		{name: "mixed-case Arm64", cpuArch: strPtr("Arm64"), expectedArch: v1alpha1.ArchitectureArm64},
		{name: "nil defaults to amd64", cpuArch: nil, expectedArch: v1alpha1.ArchitectureAmd64},
		{name: "unknown defaults to amd64", cpuArch: strPtr("sw64"), expectedArch: v1alpha1.ArchitectureAmd64},
	}

	provider := NewProvider("cn-hangzhou", new(MockECSClient))
	zones := map[string]ZoneInfo{"cn-hangzhou-h": {Available: true}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instanceTypeId := "ecs.g8y.large"
			cpuCoreCount := int32(2)
			memorySize := float32(8.0)
			ecsInstanceType := &ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
				InstanceTypeId:  &instanceTypeId,
				CpuCoreCount:    &cpuCoreCount,
				MemorySize:      &memorySize,
				CpuArchitecture: tt.cpuArch,
			}

			result := provider.convertECSInstanceType(ecsInstanceType, zones)

			assert.NotNil(t, result)
			assert.Equal(t, tt.expectedArch, result.Architecture,
				"CpuArchitecture=%v should map to %s", tt.cpuArch, tt.expectedArch)
		})
	}
}

// buildInventoryResponse constructs a DescribeAvailableResourceResponse with the
// given per-zone instance-type stock entries. status should be one of the
// stockStatus* constants.
func buildInventoryResponse(entries []struct{ zone, itID, status string }) *ecs.DescribeAvailableResourceResponse {
	zoneMap := make(map[string][]struct{ itID, status string })
	for _, e := range entries {
		zoneMap[e.zone] = append(zoneMap[e.zone], struct{ itID, status string }{e.itID, e.status})
	}
	var zones []*invZone
	for zoneID, items := range zoneMap {
		var srItems []*invSRItem
		for _, item := range items {
			itID := item.itID
			st := item.status
			srItems = append(srItems, &invSRItem{
				Value:          tea.String(itID),
				StatusCategory: tea.String(st),
			})
		}
		ar := &invResItem{
			Type:               tea.String("InstanceType"),
			SupportedResources: &invSR{SupportedResource: srItems},
		}
		zID := zoneID
		zones = append(zones, &invZone{
			ZoneId:             tea.String(zID),
			AvailableResources: &invRes{AvailableResource: []*invResItem{ar}},
		})
	}
	return &ecs.DescribeAvailableResourceResponse{
		Body: &ecs.DescribeAvailableResourceResponseBody{
			AvailableZones: &ecs.DescribeAvailableResourceResponseBodyAvailableZones{
				AvailableZone: zones,
			},
		},
	}
}

// makeZonesResponse returns a DescribeZonesResponse with the given zone IDs.
func makeZonesResponse(zoneIDs ...string) *ecs.DescribeZonesResponse {
	zones := make([]*ecs.DescribeZonesResponseBodyZonesZone, len(zoneIDs))
	for i, id := range zoneIDs {
		id := id
		zones[i] = &ecs.DescribeZonesResponseBodyZonesZone{ZoneId: &id}
	}
	return &ecs.DescribeZonesResponse{
		Body: &ecs.DescribeZonesResponseBody{
			Zones: &ecs.DescribeZonesResponseBodyZones{Zone: zones},
		},
	}
}

// makeInstanceTypesResponse returns a DescribeInstanceTypesResponse with one entry.
func makeInstanceTypesResponse(itID string, cpu int32, memGiB float32) *ecs.DescribeInstanceTypesResponse {
	arch := "X86"
	return &ecs.DescribeInstanceTypesResponse{
		Body: &ecs.DescribeInstanceTypesResponseBody{
			InstanceTypes: &ecs.DescribeInstanceTypesResponseBodyInstanceTypes{
				InstanceType: []*ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
					{InstanceTypeId: &itID, CpuCoreCount: &cpu, MemorySize: &memGiB, CpuArchitecture: &arch},
				},
			},
		},
	}
}

// --- getInventory() tests ---

func TestGetInventory_WithStock(t *testing.T) {
	mockClient := new(MockECSClient)

	postPaidResp := buildInventoryResponse([]struct{ zone, itID, status string }{
		{"cn-hangzhou-h", "ecs.g6.large", stockStatusWithStock},
		{"cn-hangzhou-i", "ecs.g6.large", stockStatusWithoutStock},     // no stock but KNOWN
		{"cn-hangzhou-h", "ecs.c6.xlarge", stockStatusClosedWithStock}, // included
	})
	spotResp := buildInventoryResponse([]struct{ zone, itID, status string }{
		{"cn-hangzhou-h", "ecs.g6.large", stockStatusWithStock},
	})
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.MatchedBy(func(r *ecs.DescribeAvailableResourceRequest) bool {
		return r.SpotStrategy != nil && *r.SpotStrategy == ecsSpotStrategyNoSpot
	})).Return(postPaidResp, nil)
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.MatchedBy(func(r *ecs.DescribeAvailableResourceRequest) bool {
		return r.SpotStrategy != nil && *r.SpotStrategy == ecsSpotStrategyAsPriceGo
	})).Return(spotResp, nil)

	provider := NewProvider("cn-hangzhou", mockClient)
	inventory := provider.getInventory(context.Background())

	assert.NotNil(t, inventory)

	// ecs.g6.large in cn-hangzhou-h: on-demand has stock, spot has stock
	assert.True(t, inventory["ecs.g6.large"]["cn-hangzhou-h"][capacityTypeOnDemand])
	assert.True(t, inventory["ecs.g6.large"]["cn-hangzhou-h"][capacityTypeSpot])

	// ecs.g6.large in cn-hangzhou-i: on-demand WithoutStock → known but hasStock=false
	require.NotNil(t, inventory["ecs.g6.large"]["cn-hangzhou-i"],
		"WithoutStock zone must still appear in inventory for drift-safe behaviour")
	assert.False(t, inventory["ecs.g6.large"]["cn-hangzhou-i"][capacityTypeOnDemand])

	// ecs.c6.xlarge in cn-hangzhou-h has ClosedWithStock → hasStock=true
	assert.True(t, inventory["ecs.c6.xlarge"]["cn-hangzhou-h"][capacityTypeOnDemand])

	mockClient.AssertExpectations(t)
}

func TestGetInventory_APIError_ReturnsNil(t *testing.T) {
	mockClient := new(MockECSClient)
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.Anything).
		Return(nil, errors.New("throttled"))

	provider := NewProvider("cn-hangzhou", mockClient)
	inventory := provider.getInventory(context.Background())

	// nil signals optimistic fallback
	assert.Nil(t, inventory)
	mockClient.AssertExpectations(t)
}

func TestGetInventory_Caching(t *testing.T) {
	mockClient := new(MockECSClient)

	resp := buildInventoryResponse([]struct{ zone, itID, status string }{
		{"cn-hangzhou-h", "ecs.g6.large", stockStatusWithStock},
	})
	// Called once per SpotStrategy (NoSpot + SpotAsPriceGo) on first call; cached thereafter
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.Anything).Return(resp, nil).Times(2)

	provider := NewProvider("cn-hangzhou", mockClient)

	inv1 := provider.getInventory(context.Background())
	inv2 := provider.getInventory(context.Background()) // should hit cache

	assert.NotNil(t, inv1)
	assert.NotNil(t, inv2)
	assert.True(t, inv1["ecs.g6.large"]["cn-hangzhou-h"][capacityTypeOnDemand])
	// API was called exactly twice (NoSpot + SpotAsPriceGo), not four times
	mockClient.AssertExpectations(t)
}

func TestGetInventory_WithoutStockIncludedAsUnavailable(t *testing.T) {
	// WithoutStock/ClosedWithoutStock entries must be recorded with hasStock=false.
	// This lets drift detection distinguish "temporarily unavailable" from "never existed",
	// preventing false InstanceTypeNotFound drift when inventory drops to zero.
	mockClient := new(MockECSClient)

	resp := buildInventoryResponse([]struct{ zone, itID, status string }{
		{"cn-hangzhou-h", "ecs.g6.large", "WithoutStock"},
		{"cn-hangzhou-h", "ecs.c6.xlarge", "ClosedWithoutStock"},
		{"cn-hangzhou-h", "ecs.r6.xlarge", stockStatusWithStock},
	})
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.Anything).Return(resp, nil)

	provider := NewProvider("cn-hangzhou", mockClient)
	inventory := provider.getInventory(context.Background())

	assert.NotNil(t, inventory)

	// WithoutStock → recorded with hasStock=false (not nil)
	require.NotNil(t, inventory["ecs.g6.large"], "WithoutStock entry must be in inventory")
	assert.False(t, inventory["ecs.g6.large"]["cn-hangzhou-h"][capacityTypeOnDemand])

	require.NotNil(t, inventory["ecs.c6.xlarge"], "ClosedWithoutStock entry must be in inventory")
	assert.False(t, inventory["ecs.c6.xlarge"]["cn-hangzhou-h"][capacityTypeOnDemand])

	// WithStock → hasStock=true
	require.NotNil(t, inventory["ecs.r6.xlarge"])
	assert.True(t, inventory["ecs.r6.xlarge"]["cn-hangzhou-h"][capacityTypeOnDemand])
}

func TestGetInventory_NonInstanceTypeResourceSkipped(t *testing.T) {
	mockClient := new(MockECSClient)

	// Build a response where the AvailableResource.Type is "SystemDisk" (not InstanceType)
	diskResp := &ecs.DescribeAvailableResourceResponse{
		Body: &ecs.DescribeAvailableResourceResponseBody{
			AvailableZones: &ecs.DescribeAvailableResourceResponseBodyAvailableZones{
				AvailableZone: []*invZone{
					{
						ZoneId: tea.String("cn-hangzhou-h"),
						AvailableResources: &invRes{
							AvailableResource: []*invResItem{
								{
									Type:               tea.String("SystemDisk"), // should be skipped
									SupportedResources: &invSR{SupportedResource: []*invSRItem{{Value: tea.String("ecs.g6.large"), StatusCategory: tea.String(stockStatusWithStock)}}},
								},
							},
						},
					},
				},
			},
		},
	}
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.Anything).Return(diskResp, nil)

	provider := NewProvider("cn-hangzhou", mockClient)
	inventory := provider.getInventory(context.Background())

	// SystemDisk entries are skipped; inventory should be empty (not nil)
	assert.NotNil(t, inventory)
	assert.Empty(t, inventory)
}

// --- List() with inventory tests ---

func TestListInventoryFiltersAbsentZones(t *testing.T) {
	mockClient := new(MockECSClient)

	// Two zones, but instance type appears only in cn-hangzhou-h (absent from cn-hangzhou-i
	// entirely — not even WithoutStock). This simulates a zone that never supported the
	// instance type, not a transient inventory shortage.
	mockClient.On("DescribeZones", mock.Anything).Return(makeZonesResponse("cn-hangzhou-h", "cn-hangzhou-i"), nil)

	invResp := buildInventoryResponse([]struct{ zone, itID, status string }{
		{"cn-hangzhou-h", "ecs.g6.large", stockStatusWithStock},
		// cn-hangzhou-i entirely absent from DescribeAvailableResource
	})
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.Anything).Return(invResp, nil)
	mockClient.On("DescribeInstanceTypes", mock.Anything, mock.Anything).
		Return(makeInstanceTypesResponse("ecs.g6.large", 2, 8.0), nil)

	provider := NewProvider("cn-hangzhou", mockClient)
	result, err := provider.List(context.Background())

	assert.NoError(t, err)
	assert.Len(t, result, 1)
	it := result[0]
	assert.Contains(t, it.Zones, "cn-hangzhou-h")
	assert.True(t, it.Zones["cn-hangzhou-h"].Available)
	// cn-hangzhou-i is absent from DescribeAvailableResource → not known → excluded
	assert.NotContains(t, it.Zones, "cn-hangzhou-i")
}

func TestListInventoryKeepsWithoutStockZoneAsUnavailable(t *testing.T) {
	// Regression test: when zone inventory drops to zero (WithoutStock), the zone must
	// stay in Zones with Available=false. Without this, GetInstanceTypes omits the
	// (instanceType, zone, capacityType) offering and the karpenter drift controller
	// falsely evicts the running node with InstanceTypeNotFound.
	mockClient := new(MockECSClient)

	mockClient.On("DescribeZones", mock.Anything).Return(makeZonesResponse("cn-hangzhou-h", "cn-hangzhou-i"), nil)

	onDemandResp := buildInventoryResponse([]struct{ zone, itID, status string }{
		{"cn-hangzhou-h", "ecs.g6.large", stockStatusWithStock},
		{"cn-hangzhou-i", "ecs.g6.large", stockStatusWithoutStock}, // inventory gone to zero
	})
	spotResp := buildInventoryResponse([]struct{ zone, itID, status string }{
		{"cn-hangzhou-h", "ecs.g6.large", stockStatusWithStock},
	})
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.MatchedBy(func(r *ecs.DescribeAvailableResourceRequest) bool {
		return r.SpotStrategy != nil && *r.SpotStrategy == ecsSpotStrategyNoSpot
	})).Return(onDemandResp, nil)
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.MatchedBy(func(r *ecs.DescribeAvailableResourceRequest) bool {
		return r.SpotStrategy != nil && *r.SpotStrategy == ecsSpotStrategyAsPriceGo
	})).Return(spotResp, nil)
	mockClient.On("DescribeInstanceTypes", mock.Anything, mock.Anything).
		Return(makeInstanceTypesResponse("ecs.g6.large", 2, 8.0), nil)

	provider := NewProvider("cn-hangzhou", mockClient)
	result, err := provider.List(context.Background())

	assert.NoError(t, err)
	require.Len(t, result, 1)
	it := result[0]

	// cn-hangzhou-h: has stock → Available=true
	require.Contains(t, it.Zones, "cn-hangzhou-h")
	assert.True(t, it.Zones["cn-hangzhou-h"].Available)
	assert.Contains(t, it.Zones["cn-hangzhou-h"].CapacityTypes, capacityTypeOnDemand)

	// cn-hangzhou-i: WithoutStock → must stay in Zones with Available=false
	require.Contains(t, it.Zones, "cn-hangzhou-i",
		"zone with WithoutStock inventory must remain in Zones so drift detection can match running nodes")
	assert.False(t, it.Zones["cn-hangzhou-i"].Available)
	assert.Empty(t, it.Zones["cn-hangzhou-i"].CapacityTypes)
	assert.Contains(t, it.Zones["cn-hangzhou-i"].KnownCapacityTypes, capacityTypeOnDemand)
}

func TestListInventoryZoneChargeTypesPopulated(t *testing.T) {
	mockClient := new(MockECSClient)

	mockClient.On("DescribeZones", mock.Anything).Return(makeZonesResponse("cn-hangzhou-h"), nil)

	onDemandResp := buildInventoryResponse([]struct{ zone, itID, status string }{
		{"cn-hangzhou-h", "ecs.g6.large", stockStatusWithStock},
	})
	spotResp := buildInventoryResponse([]struct{ zone, itID, status string }{
		{"cn-hangzhou-h", "ecs.g6.large", stockStatusWithStock},
	})
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.MatchedBy(func(r *ecs.DescribeAvailableResourceRequest) bool {
		return r.SpotStrategy != nil && *r.SpotStrategy == ecsSpotStrategyNoSpot
	})).Return(onDemandResp, nil)
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.MatchedBy(func(r *ecs.DescribeAvailableResourceRequest) bool {
		return r.SpotStrategy != nil && *r.SpotStrategy == ecsSpotStrategyAsPriceGo
	})).Return(spotResp, nil)
	mockClient.On("DescribeInstanceTypes", mock.Anything, mock.Anything).
		Return(makeInstanceTypesResponse("ecs.g6.large", 2, 8.0), nil)

	provider := NewProvider("cn-hangzhou", mockClient)
	result, err := provider.List(context.Background())

	assert.NoError(t, err)
	assert.Len(t, result, 1)
	zoneInfo, ok := result[0].Zones["cn-hangzhou-h"]
	assert.True(t, ok)
	assert.True(t, zoneInfo.Available)
	// Both capacity types should be present (on-demand + spot)
	assert.ElementsMatch(t, []string{capacityTypeOnDemand, capacityTypeSpot}, zoneInfo.CapacityTypes)
}

func TestListInventoryOptimisticFallback(t *testing.T) {
	mockClient := new(MockECSClient)

	mockClient.On("DescribeZones", mock.Anything).Return(makeZonesResponse("cn-hangzhou-h"), nil)
	// Inventory API fails → optimistic: all charge types assumed available
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.Anything).
		Return(nil, errors.New("throttled"))
	mockClient.On("DescribeInstanceTypes", mock.Anything, mock.Anything).
		Return(makeInstanceTypesResponse("ecs.g6.large", 2, 8.0), nil)

	provider := NewProvider("cn-hangzhou", mockClient)
	result, err := provider.List(context.Background())

	assert.NoError(t, err)
	assert.Len(t, result, 1)
	zoneInfo, ok := result[0].Zones["cn-hangzhou-h"]
	assert.True(t, ok)
	// Optimistic fallback: both capacity types should be present
	assert.ElementsMatch(t, []string{capacityTypeOnDemand, capacityTypeSpot}, zoneInfo.CapacityTypes)
}

func TestListInventoryExcludesInstanceTypeWithNoStockAnywhere(t *testing.T) {
	mockClient := new(MockECSClient)

	mockClient.On("DescribeZones", mock.Anything).Return(makeZonesResponse("cn-hangzhou-h"), nil)
	// Inventory has only ecs.c6.xlarge; ecs.g6.large has no stock
	invResp := buildInventoryResponse([]struct{ zone, itID, status string }{
		{"cn-hangzhou-h", "ecs.c6.xlarge", stockStatusWithStock},
	})
	mockClient.On("DescribeAvailableResource", mock.Anything, mock.Anything).Return(invResp, nil)

	cpu2, mem8 := int32(2), float32(8.0)
	cpu4, mem16 := int32(4), float32(16.0)
	arch := "X86"
	itID1, itID2 := "ecs.g6.large", "ecs.c6.xlarge"
	mockClient.On("DescribeInstanceTypes", mock.Anything, mock.Anything).Return(&ecs.DescribeInstanceTypesResponse{
		Body: &ecs.DescribeInstanceTypesResponseBody{
			InstanceTypes: &ecs.DescribeInstanceTypesResponseBodyInstanceTypes{
				InstanceType: []*ecs.DescribeInstanceTypesResponseBodyInstanceTypesInstanceType{
					{InstanceTypeId: &itID1, CpuCoreCount: &cpu2, MemorySize: &mem8, CpuArchitecture: &arch},
					{InstanceTypeId: &itID2, CpuCoreCount: &cpu4, MemorySize: &mem16, CpuArchitecture: &arch},
				},
			},
		},
	}, nil)

	provider := NewProvider("cn-hangzhou", mockClient)
	result, err := provider.List(context.Background())

	assert.NoError(t, err)
	// ecs.g6.large has no stock anywhere → excluded
	assert.Len(t, result, 1)
	assert.Equal(t, "ecs.c6.xlarge", result[0].Name)
}
