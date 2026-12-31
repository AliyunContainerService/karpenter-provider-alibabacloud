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
	"testing"
	"time"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instancetype"
	providerpricing "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/pricing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	coreapis "sigs.k8s.io/karpenter/pkg/apis/v1"
)

type fakeInstanceTypeLister struct {
	types []*instancetype.InstanceType
}

func (f *fakeInstanceTypeLister) List(_ context.Context) ([]*instancetype.InstanceType, error) {
	return f.types, nil
}

func (f *fakeInstanceTypeLister) Filter(ctx context.Context, its []*instancetype.InstanceType, reqs []instancetype.InstanceTypeRequirement) []*instancetype.InstanceType {
	return instancetype.NewProvider("cn-shanghai", nil).Filter(ctx, its, reqs)
}

type fakePricingUpdater struct {
	odCalls     [][]string
	spotCalls   [][]string
	odFresh     map[string]bool
	spotFresh   map[string]bool
	spotCursors map[string]bool
	odErr       error
	spotErr     error
	onSpotCall  func(instanceTypes []string)
}

func newFakePricingUpdater() *fakePricingUpdater {
	return &fakePricingUpdater{
		odFresh:     map[string]bool{},
		spotFresh:   map[string]bool{},
		spotCursors: map[string]bool{},
	}
}

func (f *fakePricingUpdater) UpdateOnDemandPricing(_ context.Context, instanceTypes []string) error {
	f.odCalls = append(f.odCalls, append([]string(nil), instanceTypes...))
	if f.odErr != nil {
		return f.odErr
	}
	for _, it := range instanceTypes {
		f.odFresh[it] = true
	}
	return nil
}

func (f *fakePricingUpdater) UpdateSpotPricing(_ context.Context, instanceTypes []string) error {
	f.spotCalls = append(f.spotCalls, append([]string(nil), instanceTypes...))
	if f.spotErr != nil {
		return f.spotErr
	}
	if f.onSpotCall != nil {
		f.onSpotCall(instanceTypes)
		return nil
	}
	for _, it := range instanceTypes {
		f.spotFresh[it] = true
	}
	return nil
}

func (f *fakePricingUpdater) NeedsOnDemandRefresh(it string) bool { return !f.odFresh[it] }
func (f *fakePricingUpdater) NeedsSpotRefresh(it string) bool     { return !f.spotFresh[it] || f.spotCursors[it] }
func (f *fakePricingUpdater) HasSpotCursor(it string) bool        { return f.spotCursors[it] }

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	gv := schema.GroupVersion{Group: "karpenter.sh", Version: "v1"}
	scheme.AddKnownTypes(gv,
		&coreapis.NodePool{},
		&coreapis.NodePoolList{},
	)
	metav1.AddToGroupVersion(scheme, gv)
	return scheme
}

func testIT(name string, zones map[string]instancetype.ZoneInfo) *instancetype.InstanceType {
	c := resource.MustParse("2")
	m := resource.MustParse("8Gi")
	return &instancetype.InstanceType{
		Name:         name,
		Architecture: "amd64",
		CPU:          &c,
		Memory:       &m,
		Zones:        zones,
	}
}

func TestPricingControllerScopedDualIntervalAndIncrementalRefresh(t *testing.T) {
	scheme := newTestScheme(t)
	nc := &v1alpha1.ECSNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Status: v1alpha1.ECSNodeClassStatus{
			VSwitches: []v1alpha1.VSwitch{{ID: "vsw-e", ZoneID: "cn-shanghai-e"}},
		},
	}
	np := &coreapis.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-spot"},
		Spec: coreapis.NodePoolSpec{
			Template: coreapis.NodeClaimTemplate{
				Spec: coreapis.NodeClaimTemplateSpec{
					NodeClassRef: &coreapis.NodeClassReference{Name: "default"},
					Requirements: []coreapis.NodeSelectorRequirementWithMinValues{
						{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
							Key:      coreapis.CapacityTypeLabelKey,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{"spot", "on-demand"},
						}},
						{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
							Key:      corev1.LabelInstanceTypeStable,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{"ecs.g8y.large", "ecs.g6r.large"},
						}},
					},
				},
			},
		},
	}

	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nc, np).Build()
	lister := &fakeInstanceTypeLister{
		types: []*instancetype.InstanceType{
			testIT("ecs.g8y.large", map[string]instancetype.ZoneInfo{
				"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand", "spot"}, KnownCapacityTypes: []string{"on-demand", "spot"}},
			}),
			testIT("ecs.g6r.large", map[string]instancetype.ZoneInfo{
				// Does not support spot in cn-shanghai-e -> must NOT be sent to UpdateSpotPricing
				"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand"}, KnownCapacityTypes: []string{"on-demand"}},
			}),
			testIT("ecs.unreferenced.16xlarge", map[string]instancetype.ZoneInfo{
				// Not matched by any NodePool -> must NOT be refreshed at all
				"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand", "spot"}, KnownCapacityTypes: []string{"on-demand", "spot"}},
			}),
		},
	}
	updater := newFakePricingUpdater()

	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	ctrl := NewController(kubeClient, lister, updater, 12*time.Hour).WithClock(func() time.Time { return now })

	// 1. Initial reconcile refreshes both OD (g6r + g8y) and Spot (only g8y)
	res, err := ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 30*time.Minute, res.RequeueAfter)
	assert.Equal(t, [][]string{{"ecs.g6r.large", "ecs.g8y.large"}}, updater.odCalls)
	assert.Equal(t, [][]string{{"ecs.g8y.large"}}, updater.spotCalls)

	// 2. Immediate reconcile (e.g. unrelated NodePool status event) makes ZERO API calls
	now = now.Add(1 * time.Minute)
	_, err = ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Len(t, updater.odCalls, 1)
	assert.Len(t, updater.spotCalls, 1)

	// 3. New NodePool adds ecs.r8y.large -> incremental refresh queries ONLY the new missing type
	lister.types = append(lister.types, testIT("ecs.r8y.large", map[string]instancetype.ZoneInfo{
		"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand", "spot"}, KnownCapacityTypes: []string{"on-demand", "spot"}},
	}))
	np2 := &coreapis.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-od-only"},
		Spec: coreapis.NodePoolSpec{
			Template: coreapis.NodeClaimTemplate{
				Spec: coreapis.NodeClaimTemplateSpec{
					NodeClassRef: &coreapis.NodeClassReference{Name: "default"},
					Requirements: []coreapis.NodeSelectorRequirementWithMinValues{
						{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
							Key:      coreapis.CapacityTypeLabelKey,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{"on-demand"},
						}},
						{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
							Key:      corev1.LabelInstanceTypeStable,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{"ecs.r8y.large"},
						}},
					},
				},
			},
		},
	}
	require.NoError(t, kubeClient.Create(context.Background(), np2))

	now = now.Add(1 * time.Minute)
	_, err = ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"ecs.r8y.large"}, updater.odCalls[1])
	// pool-od-only does not allow spot, so r8y.large is NOT added to spot calls
	assert.Len(t, updater.spotCalls, 1)

	// 4. Advance +30m -> Spot full refresh runs, On-Demand does NOT
	now = now.Add(30 * time.Minute)
	_, err = ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Len(t, updater.odCalls, 2)
	assert.Len(t, updater.spotCalls, 2)
	assert.Equal(t, []string{"ecs.g8y.large"}, updater.spotCalls[1])

	// 5. Advance +12h -> both On-Demand and Spot full refresh run
	now = now.Add(12 * time.Hour)
	_, err = ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Len(t, updater.odCalls, 3)
	assert.Equal(t, []string{"ecs.g6r.large", "ecs.g8y.large", "ecs.r8y.large"}, updater.odCalls[2])
	assert.Len(t, updater.spotCalls, 3)
}

func TestPricingControllerThrottleBackoff(t *testing.T) {
	scheme := newTestScheme(t)
	nc := &v1alpha1.ECSNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Status: v1alpha1.ECSNodeClassStatus{
			VSwitches: []v1alpha1.VSwitch{{ID: "vsw-e", ZoneID: "cn-shanghai-e"}},
		},
	}
	np := &coreapis.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool"},
		Spec: coreapis.NodePoolSpec{
			Template: coreapis.NodeClaimTemplate{
				Spec: coreapis.NodeClaimTemplateSpec{
					NodeClassRef: &coreapis.NodeClassReference{Name: "default"},
				},
			},
		},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nc, np).Build()
	lister := &fakeInstanceTypeLister{
		types: []*instancetype.InstanceType{
			testIT("ecs.g8y.large", map[string]instancetype.ZoneInfo{
				"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand"}, KnownCapacityTypes: []string{"on-demand"}},
			}),
		},
	}
	updater := newFakePricingUpdater()
	updater.odErr = providerpricing.ErrThrottled

	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	ctrl := NewController(kubeClient, lister, updater, 12*time.Hour).WithClock(func() time.Time { return now })

	res1, err := ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2*time.Minute, res1.RequeueAfter)

	res2, err := ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 4*time.Minute, res2.RequeueAfter)

	res3, err := ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 8*time.Minute, res3.RequeueAfter)

	// Recovery resets backoff
	updater.odErr = nil
	res4, err := ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 30*time.Minute, res4.RequeueAfter)
}

func TestPricingControllerBatchedRequeueAndMidCycleThrottleRecovery(t *testing.T) {
	scheme := newTestScheme(t)
	nc := &v1alpha1.ECSNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Status: v1alpha1.ECSNodeClassStatus{
			VSwitches: []v1alpha1.VSwitch{{ID: "vsw-e", ZoneID: "cn-shanghai-e"}},
		},
	}
	np := &coreapis.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-batch"},
		Spec: coreapis.NodePoolSpec{
			Template: coreapis.NodeClaimTemplate{
				Spec: coreapis.NodeClaimTemplateSpec{
					NodeClassRef: &coreapis.NodeClassReference{Name: "default"},
					Requirements: []coreapis.NodeSelectorRequirementWithMinValues{
						{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
							Key:      coreapis.CapacityTypeLabelKey,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{"on-demand", "spot"},
						}},
					},
				},
			},
		},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nc, np).Build()

	odSpotZone := map[string]instancetype.ZoneInfo{
		"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand", "spot"}, KnownCapacityTypes: []string{"on-demand", "spot"}},
	}
	odOnlyZone := map[string]instancetype.ZoneInfo{
		"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand"}, KnownCapacityTypes: []string{"on-demand"}},
	}
	lister := &fakeInstanceTypeLister{
		types: []*instancetype.InstanceType{
			testIT("ecs.t1.large", odSpotZone),
			testIT("ecs.t2.large", odSpotZone),
			testIT("ecs.t3.large", odSpotZone),
			testIT("ecs.t4.large", odOnlyZone),
			testIT("ecs.t5.large", odOnlyZone),
		},
	}
	updater := newFakePricingUpdater()
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	ctrl := NewController(kubeClient, lister, updater, 12*time.Hour).
		WithBatching(2, 1*time.Second).
		WithClock(func() time.Time { return now })

	// Reconcile 1: OD batch [t1, t2] -> RequeueAfter 1s
	res, err := ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.Equal(t, [][]string{{"ecs.t1.large", "ecs.t2.large"}}, updater.odCalls)
	assert.Empty(t, updater.spotCalls)

	// Reconcile 2: OD batch [t3, t4] -> RequeueAfter 1s
	now = now.Add(1 * time.Second)
	res, err = ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.Equal(t, []string{"ecs.t3.large", "ecs.t4.large"}, updater.odCalls[1])

	// Reconcile 3: OD batch [t5] (1) + Spot batch [t1] (1) == budget 2 -> RequeueAfter 1s
	now = now.Add(1 * time.Second)
	res, err = ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res.RequeueAfter)
	assert.Equal(t, []string{"ecs.t5.large"}, updater.odCalls[2])
	assert.Equal(t, [][]string{{"ecs.t1.large"}}, updater.spotCalls)

	// Reconcile 4: Throttled mid-spot-cycle -> backoff 2m, unattempted types preserved
	now = now.Add(1 * time.Second)
	updater.spotErr = providerpricing.ErrThrottled
	res, err = ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2*time.Minute, res.RequeueAfter)

	// Reconcile 5: Throttle clears -> resumes remaining [t2, t3] and finishes cycle -> 30m
	now = now.Add(2 * time.Minute)
	updater.spotErr = nil
	res, err = ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 30*time.Minute, res.RequeueAfter)
	assert.Equal(t, []string{"ecs.t2.large", "ecs.t3.large"}, updater.spotCalls[len(updater.spotCalls)-1])
}

func TestPricingControllerResumesTruncatedSpotCursor(t *testing.T) {
	scheme := newTestScheme(t)
	nc := &v1alpha1.ECSNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Status: v1alpha1.ECSNodeClassStatus{
			VSwitches: []v1alpha1.VSwitch{{ID: "vsw-e", ZoneID: "cn-shanghai-e"}},
		},
	}
	np := &coreapis.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-cursor"},
		Spec: coreapis.NodePoolSpec{
			Template: coreapis.NodeClaimTemplate{
				Spec: coreapis.NodeClaimTemplateSpec{
					NodeClassRef: &coreapis.NodeClassReference{Name: "default"},
					Requirements: []coreapis.NodeSelectorRequirementWithMinValues{
						{NodeSelectorRequirement: corev1.NodeSelectorRequirement{
							Key:      coreapis.CapacityTypeLabelKey,
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{"spot"},
						}},
					},
				},
			},
		},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nc, np).Build()
	lister := &fakeInstanceTypeLister{
		types: []*instancetype.InstanceType{
			testIT("ecs.g8y.large", map[string]instancetype.ZoneInfo{
				"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand", "spot"}, KnownCapacityTypes: []string{"on-demand", "spot"}},
			}),
		},
	}
	updater := newFakePricingUpdater()
	spotCallNum := 0
	updater.onSpotCall = func(its []string) {
		spotCallNum++
		for _, it := range its {
			if spotCallNum == 1 {
				// First call truncated: save cursor, not fresh yet
				updater.spotCursors[it] = true
			} else {
				// Second call completes remaining pages: clear cursor, mark fresh
				delete(updater.spotCursors, it)
				updater.spotFresh[it] = true
			}
		}
	}

	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	ctrl := NewController(kubeClient, lister, updater, 12*time.Hour).
		WithBatching(5, 1*time.Second).
		WithClock(func() time.Time { return now })

	// Pass 1: OD finishes + Spot pass 1 hits cursor -> must requeue in 1s (NOT 30m)
	res1, err := ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1*time.Second, res1.RequeueAfter)
	assert.Len(t, updater.spotCalls, 1)

	// Pass 2: Spot pass 2 clears cursor -> finishes cycle and returns 30m
	now = now.Add(1 * time.Second)
	res2, err := ctrl.Reconcile(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 30*time.Minute, res2.RequeueAfter)
	assert.Len(t, updater.spotCalls, 2)
}

func TestPricingControllerLabelOnlySpotNodePool(t *testing.T) {
	scheme := newTestScheme(t)
	nc := &v1alpha1.ECSNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Status: v1alpha1.ECSNodeClassStatus{
			VSwitches: []v1alpha1.VSwitch{{ID: "vsw-e", ZoneID: "cn-shanghai-e"}},
		},
	}
	// Declare spot capacity-type and instance-type purely via Template.Labels (no Spec.Requirements).
	np := &coreapis.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-label-spot"},
		Spec: coreapis.NodePoolSpec{
			Template: coreapis.NodeClaimTemplate{
				ObjectMeta: coreapis.ObjectMeta{
					Labels: map[string]string{
						coreapis.CapacityTypeLabelKey: v1alpha1.CapacityTypeSpot,
						v1alpha1.LabelInstanceType:    "ecs.g8y.large",
					},
				},
				Spec: coreapis.NodeClaimTemplateSpec{
					NodeClassRef: &coreapis.NodeClassReference{Name: "default"},
				},
			},
		},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nc, np).Build()
	lister := &fakeInstanceTypeLister{
		types: []*instancetype.InstanceType{
			testIT("ecs.g8y.large", map[string]instancetype.ZoneInfo{
				"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand", "spot"}, KnownCapacityTypes: []string{"on-demand", "spot"}},
			}),
			testIT("ecs.c8y.large", map[string]instancetype.ZoneInfo{
				"cn-shanghai-e": {Available: true, CapacityTypes: []string{"on-demand", "spot"}, KnownCapacityTypes: []string{"on-demand", "spot"}},
			}),
		},
	}

	updater := newFakePricingUpdater()
	ctrl := NewController(kubeClient, lister, updater, 12*time.Hour)
	_, err := ctrl.Reconcile(context.Background())
	require.NoError(t, err)

	require.Len(t, updater.odCalls, 1)
	assert.Equal(t, []string{"ecs.g8y.large"}, updater.odCalls[0])
	require.Len(t, updater.spotCalls, 1)
	assert.Equal(t, []string{"ecs.g8y.large"}, updater.spotCalls[0])
}
