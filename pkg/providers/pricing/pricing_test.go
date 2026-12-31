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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
	providererrors "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/errors"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instancetype"
	ecs "github.com/alibabacloud-go/ecs-20140526/v5/client"
	"github.com/alibabacloud-go/tea/tea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
)

type MockECSClient struct {
	mock.Mock
}

func (m *MockECSClient) RunInstances(ctx context.Context, request *ecs.RunInstancesRequest) (*ecs.RunInstancesResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) DescribeInstances(ctx context.Context, request *ecs.DescribeInstancesRequest) (*ecs.DescribeInstancesResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) DeleteInstances(ctx context.Context, request *ecs.DeleteInstancesRequest) (*ecs.DeleteInstancesResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) TagResources(ctx context.Context, request *ecs.TagResourcesRequest) (*ecs.TagResourcesResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) CreateLaunchTemplate(ctx context.Context, request *ecs.CreateLaunchTemplateRequest) (*ecs.CreateLaunchTemplateResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) DescribeLaunchTemplates(ctx context.Context, request *ecs.DescribeLaunchTemplatesRequest) (*ecs.DescribeLaunchTemplatesResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) DeleteLaunchTemplate(ctx context.Context, request *ecs.DeleteLaunchTemplateRequest) (*ecs.DeleteLaunchTemplateResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) DescribeInstanceTypes(ctx context.Context, instanceTypes []string) (*ecs.DescribeInstanceTypesResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) DescribeZones(ctx context.Context) (*ecs.DescribeZonesResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) DescribeAvailableResource(ctx context.Context, request *ecs.DescribeAvailableResourceRequest) (*ecs.DescribeAvailableResourceResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) DescribeImages(ctx context.Context, imageIDs []string, filters map[string]string) ([]ecs.DescribeImagesResponseBodyImagesImage, error) {
	panic("not implemented")
}
func (m *MockECSClient) DescribeSecurityGroups(ctx context.Context, id string, name string, tags map[string]string) (*ecs.DescribeSecurityGroupsResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) DescribeCapacityReservations(ctx context.Context, id string, tags map[string]string) (*ecs.DescribeCapacityReservationsResponse, error) {
	panic("not implemented")
}
func (m *MockECSClient) DescribePrice(ctx context.Context, request *ecs.DescribePriceRequest) (*ecs.DescribePriceResponse, error) {
	args := m.Called(ctx, request)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*ecs.DescribePriceResponse), args.Error(1)
}
func (m *MockECSClient) DescribeSpotPriceHistory(ctx context.Context, request *ecs.DescribeSpotPriceHistoryRequest) (*ecs.DescribeSpotPriceHistoryResponse, error) {
	args := m.Called(ctx, request)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*ecs.DescribeSpotPriceHistoryResponse), args.Error(1)
}

func makeInstanceType(name, cpu, mem string, gpu int64) *instancetype.InstanceType {
	c := resource.MustParse(cpu)
	m := resource.MustParse(mem)
	it := &instancetype.InstanceType{
		Name:   name,
		CPU:    &c,
		Memory: &m,
	}
	if gpu > 0 {
		g := resource.NewQuantity(gpu, resource.DecimalSI)
		it.GPU = &instancetype.GPU{Count: g}
	}
	return it
}

func priceResp(tradePrice, origPrice float32, currency string) *ecs.DescribePriceResponse {
	return &ecs.DescribePriceResponse{
		Body: &ecs.DescribePriceResponseBody{
			PriceInfo: &ecs.DescribePriceResponseBodyPriceInfo{
				Price: &ecs.DescribePriceResponseBodyPriceInfoPrice{
					TradePrice:    tea.Float32(tradePrice),
					OriginalPrice: tea.Float32(origPrice),
					Currency:      tea.String(currency),
				},
			},
		},
	}
}

func priceRespWithDetail(totalTrade, instanceTrade, diskTrade float32, currency string) *ecs.DescribePriceResponse {
	return &ecs.DescribePriceResponse{
		Body: &ecs.DescribePriceResponseBody{
			PriceInfo: &ecs.DescribePriceResponseBodyPriceInfo{
				Price: &ecs.DescribePriceResponseBodyPriceInfoPrice{
					TradePrice: tea.Float32(totalTrade),
					Currency:   tea.String(currency),
					DetailInfos: &ecs.DescribePriceResponseBodyPriceInfoPriceDetailInfos{
						DetailInfo: []*ecs.DescribePriceResponseBodyPriceInfoPriceDetailInfosDetailInfo{
							{
								Resource:   tea.String("systemDisk"),
								TradePrice: tea.Float32(diskTrade),
							},
							{
								Resource:   tea.String("instanceType"),
								TradePrice: tea.Float32(instanceTrade),
							},
						},
					},
				},
			},
		},
	}
}

func TestResolvePriceTwoTierFallbackAndGPUOrdering(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p := NewProvider("cn-shanghai", nil, WithClock(func() time.Time { return now }))

	// Before live refresh: Level 2 resource heuristic estimate (never 0)
	small := makeInstanceType("ecs.c8y.large", "2", "4Gi", 0)
	big := makeInstanceType("ecs.r8y.4xlarge", "16", "128Gi", 0)
	gpuSmall := makeInstanceType("ecs.gn6i-c4g1.xlarge", "4", "15Gi", 1)

	odSmall, odSrc := p.ResolvePrice(small, "cn-shanghai-e", v1alpha1.CapacityTypeOnDemand)
	spotSmall, spotSrc := p.ResolvePrice(small, "cn-shanghai-e", v1alpha1.CapacityTypeSpot)
	odBig, _ := p.ResolvePrice(big, "cn-shanghai-e", v1alpha1.CapacityTypeOnDemand)
	odGPU, _ := p.ResolvePrice(gpuSmall, "cn-shanghai-e", v1alpha1.CapacityTypeOnDemand)

	assert.Equal(t, SourceEstimated, odSrc)
	assert.Equal(t, SourceEstimated, spotSrc)
	assert.Greater(t, odSmall, 0.0)
	assert.InDelta(t, odSmall*DefaultSpotDiscount, spotSmall, 1e-6)
	assert.Less(t, spotSmall, odSmall)
	assert.Less(t, odSmall, odBig)
	assert.Greater(t, odGPU, odBig, "GPU instance type must sort more expensive than general-purpose types")

	// Unknown nil CPU/Memory sorts last
	unknown := &instancetype.InstanceType{Name: "ecs.unknown"}
	pUnknown, _ := p.ResolvePrice(unknown, "cn-shanghai-e", v1alpha1.CapacityTypeOnDemand)
	assert.Equal(t, unknownSizeSentinel, pUnknown)
}

func TestUpdateOnDemandPricingDetailInfosDiskFallbackAndCurrencyAlignment(t *testing.T) {
	t.Run("extracts pure compute price from DetailInfos and locks USD currency", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		mockECS := new(MockECSClient)
		p := NewProvider(
			"ap-southeast-1",
			mockECS,
			WithClock(func() time.Time { return now }),
			WithOnDemandStaleTTL(2*time.Hour),
		)

		mockECS.On("DescribePrice", mock.Anything, mock.MatchedBy(func(req *ecs.DescribePriceRequest) bool {
			return tea.StringValue(req.InstanceType) == "ecs.g7.large" &&
				tea.StringValue(req.PriceUnit) == "Hour" &&
				tea.Int32Value(req.Period) == 1 &&
				tea.StringValue(req.SpotStrategy) == "NoSpot" &&
				req.SystemDisk != nil &&
				tea.StringValue(req.SystemDisk.Category) == "cloud_essd" &&
				tea.Int32Value(req.SystemDisk.Size) == 20
		})).Return(priceRespWithDetail(0.080, 0.072, 0.008, "USD"), nil).Once()

		require.NoError(t, p.UpdateOnDemandPricing(context.Background(), []string{"ecs.g7.large"}))
		assert.Equal(t, "USD", p.Currency())

		g7 := makeInstanceType("ecs.g7.large", "2", "8Gi", 0)
		price, src := p.ResolvePrice(g7, "ap-southeast-1a", v1alpha1.CapacityTypeOnDemand)
		assert.Equal(t, SourceECS, src)
		assert.InDelta(t, 0.072, price, 1e-6, "must extract pure instanceType compute price, excluding systemDisk")
		assert.False(t, p.NeedsOnDemandRefresh("ecs.g7.large"))

		// Spot without live spot price uses discounted live OD price
		spotPrice, spotSrc := p.ResolvePrice(g7, "ap-southeast-1a", v1alpha1.CapacityTypeSpot)
		assert.Equal(t, SourceECS, spotSrc)
		assert.InDelta(t, 0.036, spotPrice, 1e-6)

		// Unrefreshed fallback type is scaled to USD so relative ordering stays valid
		r8yBig := makeInstanceType("ecs.r8y.4xlarge", "16", "128Gi", 0)
		bigPrice, bigSrc := p.ResolvePrice(r8yBig, "ap-southeast-1a", v1alpha1.CapacityTypeOnDemand)
		assert.Equal(t, SourceEstimated, bigSrc)
		assert.Greater(t, bigPrice, price)
		assert.Less(t, bigPrice, 1.0, "USD-scaled heuristic price should be in USD scale, not raw CNY")

		// Advance past stale TTL -> falls back to heuristic and marks refresh needed
		now = now.Add(3 * time.Hour)
		_, expiredSrc := p.ResolvePrice(g7, "ap-southeast-1a", v1alpha1.CapacityTypeOnDemand)
		assert.Equal(t, SourceEstimated, expiredSrc)
		assert.True(t, p.NeedsOnDemandRefresh("ecs.g7.large"))
	})

	t.Run("retries with cloud_efficiency when cloud_essd is rejected on legacy family", func(t *testing.T) {
		for _, errCode := range []string{errCodeInvalidSystemDiskCategory, errCodeInstanceTypeNotSupportDiskCat} {
			mockECS := new(MockECSClient)
			p := NewProvider("cn-hangzhou", mockECS)

			mockECS.On("DescribePrice", mock.Anything, mock.MatchedBy(func(req *ecs.DescribePriceRequest) bool {
				return req.SystemDisk != nil && tea.StringValue(req.SystemDisk.Category) == "cloud_essd"
			})).Return(nil, &tea.SDKError{Code: tea.String(errCode)}).Once()

			mockECS.On("DescribePrice", mock.Anything, mock.MatchedBy(func(req *ecs.DescribePriceRequest) bool {
				return req.SystemDisk != nil && tea.StringValue(req.SystemDisk.Category) == "cloud_efficiency"
			})).Return(priceRespWithDetail(0.7198, 0.71, 0.0098, "CNY"), nil).Once()

			require.NoError(t, p.UpdateOnDemandPricing(context.Background(), []string{"ecs.n4.large"}))
			price, ok := p.OnDemandPrice("ecs.n4.large")
			require.True(t, ok)
			assert.InDelta(t, 0.71, price, 1e-6)
			mockECS.AssertExpectations(t)
		}
	})

	t.Run("scales heuristic estimate for JPY accounts", func(t *testing.T) {
		mockECS := new(MockECSClient)
		p := NewProvider("ap-northeast-1", mockECS)

		mockECS.On("DescribePrice", mock.Anything, mock.Anything).
			Return(priceRespWithDetail(12.0, 11.0, 1.0, "JPY"), nil).Once()

		require.NoError(t, p.UpdateOnDemandPricing(context.Background(), []string{"ecs.g7.large"}))
		assert.Equal(t, "JPY", p.Currency())

		big := makeInstanceType("ecs.r8y.4xlarge", "16", "128Gi", 0)
		bigJPY, src := p.ResolvePrice(big, "ap-northeast-1a", v1alpha1.CapacityTypeOnDemand)
		assert.Equal(t, SourceEstimated, src)
		assert.Greater(t, bigJPY, 11.0, "16C JPY-scaled estimate must be greater than 2C live JPY price")
	})
}

func TestUpdateSpotPricingMultiZoneAndPagination(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	mockECS := new(MockECSClient)
	p := NewProvider(
		"cn-shanghai",
		mockECS,
		WithClock(func() time.Time { return now }),
		WithSpotStaleTTL(2*time.Hour),
	)

	// Page 1 returns two zones with older & newer timestamps, plus NextOffset=2
	mockECS.On("DescribeSpotPriceHistory", mock.Anything, mock.MatchedBy(func(req *ecs.DescribeSpotPriceHistoryRequest) bool {
		return tea.StringValue(req.InstanceType) == "ecs.g8y.large" &&
			req.ZoneId == nil &&
			req.Offset == nil
	})).Return(&ecs.DescribeSpotPriceHistoryResponse{
		Body: &ecs.DescribeSpotPriceHistoryResponseBody{
			Currency:   tea.String("CNY"),
			NextOffset: tea.Int32(2),
			SpotPrices: &ecs.DescribeSpotPriceHistoryResponseBodySpotPrices{
				SpotPriceType: []*ecs.DescribeSpotPriceHistoryResponseBodySpotPricesSpotPriceType{
					{
						InstanceType: tea.String("ecs.g8y.large"),
						ZoneId:       tea.String("cn-shanghai-e"),
						SpotPrice:    tea.Float32(0.15),
						Timestamp:    tea.String(now.Add(-2 * time.Hour).Format(time.RFC3339)),
					},
					{
						InstanceType: tea.String("ecs.g8y.large"),
						ZoneId:       tea.String("cn-shanghai-e"),
						SpotPrice:    tea.Float32(0.11),
						Timestamp:    tea.String(now.Add(-30 * time.Minute).Format(time.RFC3339)),
					},
					{
						// Stale > 24h record must be ignored
						InstanceType: tea.String("ecs.g8y.large"),
						ZoneId:       tea.String("cn-shanghai-stale"),
						SpotPrice:    tea.Float32(0.01),
						Timestamp:    tea.String(now.Add(-48 * time.Hour).Format(time.RFC3339)),
					},
				},
			},
		},
	}, nil).Once()

	// Page 2 returns zone l and NextOffset=0
	mockECS.On("DescribeSpotPriceHistory", mock.Anything, mock.MatchedBy(func(req *ecs.DescribeSpotPriceHistoryRequest) bool {
		return tea.StringValue(req.InstanceType) == "ecs.g8y.large" &&
			tea.Int32Value(req.Offset) == 2
	})).Return(&ecs.DescribeSpotPriceHistoryResponse{
		Body: &ecs.DescribeSpotPriceHistoryResponseBody{
			Currency:   tea.String("CNY"),
			NextOffset: tea.Int32(0),
			SpotPrices: &ecs.DescribeSpotPriceHistoryResponseBodySpotPrices{
				SpotPriceType: []*ecs.DescribeSpotPriceHistoryResponseBodySpotPricesSpotPriceType{
					{
						InstanceType: tea.String("ecs.g8y.large"),
						ZoneId:       tea.String("cn-shanghai-l"),
						SpotPrice:    tea.Float32(0.09),
						Timestamp:    tea.String(now.Add(-10 * time.Minute).Format(time.RFC3339)),
					},
				},
			},
		},
	}, nil).Once()

	require.NoError(t, p.UpdateSpotPricing(context.Background(), []string{"ecs.g8y.large"}))

	g8y := makeInstanceType("ecs.g8y.large", "2", "8Gi", 0)
	priceE, srcE := p.ResolvePrice(g8y, "cn-shanghai-e", v1alpha1.CapacityTypeSpot)
	assert.Equal(t, SourceECS, srcE)
	assert.InDelta(t, 0.11, priceE, 1e-6)

	priceL, srcL := p.ResolvePrice(g8y, "cn-shanghai-l", v1alpha1.CapacityTypeSpot)
	assert.Equal(t, SourceECS, srcL)
	assert.InDelta(t, 0.09, priceL, 1e-6)

	// Stale zone was ignored -> falls back to discounted heuristic estimate
	_, srcStale := p.ResolvePrice(g8y, "cn-shanghai-stale", v1alpha1.CapacityTypeSpot)
	assert.Equal(t, SourceEstimated, srcStale)
	assert.False(t, p.NeedsSpotRefresh("ecs.g8y.large"))
	assert.False(t, p.HasSpotCursor("ecs.g8y.large"))
}

func TestUpdateSpotPricingPaginationTruncationAndCursorContinuation(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	mockECS := new(MockECSClient)
	p := NewProvider(
		"cn-shanghai",
		mockECS,
		WithClock(func() time.Time { return now }),
		WithSpotStaleTTL(2*time.Hour),
		WithMaxSpotHistoryPages(5),
	)

	// Simulate 6 pages total: pages 1..5 each return NextOffset > 0 (hitting maxSpotHistoryPages=5)
	zones := []string{"cn-shanghai-a", "cn-shanghai-b", "cn-shanghai-c", "cn-shanghai-d", "cn-shanghai-e", "cn-shanghai-f"}
	for idx := 0; idx < 5; idx++ {
		expectedOffset := int32(idx * 10)
		nextOffset := int32((idx + 1) * 10)
		zone := zones[idx]
		price := float32(0.10 + float64(idx)*0.01)
		mockECS.On("DescribeSpotPriceHistory", mock.Anything, mock.MatchedBy(func(req *ecs.DescribeSpotPriceHistoryRequest) bool {
			return tea.StringValue(req.InstanceType) == "ecs.g8y.large" &&
				tea.Int32Value(req.Offset) == expectedOffset
		})).Return(&ecs.DescribeSpotPriceHistoryResponse{
			Body: &ecs.DescribeSpotPriceHistoryResponseBody{
				Currency:   tea.String("CNY"),
				NextOffset: tea.Int32(nextOffset),
				SpotPrices: &ecs.DescribeSpotPriceHistoryResponseBodySpotPrices{
					SpotPriceType: []*ecs.DescribeSpotPriceHistoryResponseBodySpotPricesSpotPriceType{
						{
							InstanceType: tea.String("ecs.g8y.large"),
							ZoneId:       tea.String(zone),
							SpotPrice:    tea.Float32(price),
							Timestamp:    tea.String(now.Add(-5 * time.Minute).Format(time.RFC3339)),
						},
					},
				},
			},
		}, nil).Once()
	}

	// Pass 1 hits 5-page cap with NextOffset=50: partial zones saved, NOT marked complete, cursor saved.
	require.NoError(t, p.UpdateSpotPricing(context.Background(), []string{"ecs.g8y.large"}))
	assert.True(t, p.HasSpotCursor("ecs.g8y.large"), "truncated pagination must retain continuation cursor")
	assert.True(t, p.NeedsSpotRefresh("ecs.g8y.large"), "truncated type must NOT be marked completely refreshed")

	g8y := makeInstanceType("ecs.g8y.large", "2", "8Gi", 0)
	priceA, srcA := p.ResolvePrice(g8y, "cn-shanghai-a", v1alpha1.CapacityTypeSpot)
	assert.Equal(t, SourceECS, srcA)
	assert.InDelta(t, 0.10, priceA, 1e-6)
	_, srcFBefore := p.ResolvePrice(g8y, "cn-shanghai-f", v1alpha1.CapacityTypeSpot)
	assert.Equal(t, SourceEstimated, srcFBefore, "page-6 zone should not be populated yet")

	// Page 6 resumes directly from Offset=50 and terminates with NextOffset=0.
	mockECS.On("DescribeSpotPriceHistory", mock.Anything, mock.MatchedBy(func(req *ecs.DescribeSpotPriceHistoryRequest) bool {
		return tea.StringValue(req.InstanceType) == "ecs.g8y.large" &&
			tea.Int32Value(req.Offset) == 50
	})).Return(&ecs.DescribeSpotPriceHistoryResponse{
		Body: &ecs.DescribeSpotPriceHistoryResponseBody{
			Currency:   tea.String("CNY"),
			NextOffset: tea.Int32(0),
			SpotPrices: &ecs.DescribeSpotPriceHistoryResponseBodySpotPrices{
				SpotPriceType: []*ecs.DescribeSpotPriceHistoryResponseBodySpotPricesSpotPriceType{
					{
						InstanceType: tea.String("ecs.g8y.large"),
						ZoneId:       tea.String("cn-shanghai-f"),
						SpotPrice:    tea.Float32(0.08),
						Timestamp:    tea.String(now.Add(-5 * time.Minute).Format(time.RFC3339)),
					},
				},
			},
		},
	}, nil).Once()

	// Pass 2 completes the remaining page, clears cursor, and marks refreshed.
	now = now.Add(1 * time.Second)
	require.NoError(t, p.UpdateSpotPricing(context.Background(), []string{"ecs.g8y.large"}))
	assert.False(t, p.HasSpotCursor("ecs.g8y.large"), "cursor must be cleared once NextOffset=0")
	assert.False(t, p.NeedsSpotRefresh("ecs.g8y.large"), "type must be marked refreshed after final page")

	priceF, srcFAfter := p.ResolvePrice(g8y, "cn-shanghai-f", v1alpha1.CapacityTypeSpot)
	assert.Equal(t, SourceECS, srcFAfter)
	assert.InDelta(t, 0.08, priceF, 1e-6)
	mockECS.AssertExpectations(t)
}

func TestUpdatePricingThrottlingCircuitBreakerAndPermissionDegradation(t *testing.T) {
	t.Run("throttling circuit breaker trips after 3 consecutive throttles", func(t *testing.T) {
		mockECS := new(MockECSClient)
		var calls atomic.Int32
		mockECS.On("DescribePrice", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			calls.Add(1)
		}).Return(nil, &tea.SDKError{Code: tea.String(providererrors.ErrCodeThrottlingUser)})

		p := NewProvider("cn-shanghai", mockECS, WithConcurrency(1))
		types := []string{"ecs.a", "ecs.b", "ecs.c", "ecs.d", "ecs.e", "ecs.f"}
		err := p.UpdateOnDemandPricing(context.Background(), types)
		assert.True(t, stderrors.Is(err, ErrThrottled))
		assert.Equal(t, int32(maxConsecutiveThrottles), calls.Load(), "should abort remaining calls once breaker trips")
	})

	t.Run("Forbidden.RAM gracefully degrades without error and aborts round", func(t *testing.T) {
		mockECS := new(MockECSClient)
		var calls atomic.Int32
		mockECS.On("DescribePrice", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			calls.Add(1)
		}).Return(nil, &tea.SDKError{Code: tea.String(providererrors.ErrCodeForbiddenRAM)})

		p := NewProvider("cn-shanghai", mockECS, WithConcurrency(1))
		err := p.UpdateOnDemandPricing(context.Background(), []string{"ecs.a", "ecs.b", "ecs.c"})
		assert.NoError(t, err)
		assert.Equal(t, int32(1), calls.Load())
	})

	t.Run("negative cache suppresses repeated lookups for unsupported type", func(t *testing.T) {
		mockECS := new(MockECSClient)
		mockECS.On("DescribePrice", mock.Anything, mock.Anything).
			Return(nil, &tea.SDKError{Code: tea.String(providererrors.ErrCodeInvalidInstanceType)}).Once()

		p := NewProvider("cn-shanghai", mockECS, WithConcurrency(1))
		require.NoError(t, p.UpdateOnDemandPricing(context.Background(), []string{"ecs.unsupported"}))
		assert.False(t, p.NeedsOnDemandRefresh("ecs.unsupported"))

		// Second call must hit negative cache and make zero ECS API calls
		require.NoError(t, p.UpdateOnDemandPricing(context.Background(), []string{"ecs.unsupported"}))
		mockECS.AssertExpectations(t)
	})
}

func TestPricingProviderConcurrentReadWrite(t *testing.T) {
	mockECS := new(MockECSClient)
	mockECS.On("DescribePrice", mock.Anything, mock.Anything).Return(priceResp(0.25, 0.30, "CNY"), nil)

	p := NewProvider("cn-shanghai", mockECS, WithConcurrency(4))
	it := makeInstanceType("ecs.g8y.large", "2", "8Gi", 0)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				price, _ := p.ResolvePrice(it, "cn-shanghai-e", v1alpha1.CapacityTypeOnDemand)
				assert.Greater(t, price, 0.0)
			}
		}()
	}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_ = p.UpdateOnDemandPricing(context.Background(), []string{"ecs.g8y.large"})
			}
		}()
	}
	wg.Wait()
}
