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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/apis/v1alpha1"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/clients"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/errors"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/operator/options"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/bootstrap"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/cluster"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/imagefamily"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instance"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instanceprofile"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/instancetype"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/launchtemplate"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/pricing"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/securitygroup"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/providers/vswitch"
	ecsutil "github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/utils/ecs"
	"github.com/AliyunContainerService/karpenter-provider-alibabacloud/pkg/utils/securitygroups"
	"github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/karpenter/pkg/events"

	"sigs.k8s.io/controller-runtime/pkg/client"
	coreapis "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	karpenterresources "sigs.k8s.io/karpenter/pkg/utils/resources"
)

// CloudProvider implements the Karpenter CloudProvider interface for Alibaba Cloud
// This is the main integration point between Karpenter Core and Alibaba Cloud
type CloudProvider struct {
	// Kubernetes client for accessing cluster resources
	kubeClient client.Client

	// Providers for Alibaba Cloud resources
	instanceProvider        *instance.Provider
	instanceTypeProvider    *instancetype.Provider
	imageFamilyProvider     *imagefamily.Provider
	vswitchProvider         *vswitch.Provider
	securityGroupProvider   *securitygroup.Provider
	pricingProvider         *pricing.Provider
	launchTemplateProvider  *launchtemplate.Provider
	bootstrapProvider       *bootstrap.Provider
	instanceProfileProvider *instanceprofile.Provider
	csClient                clients.CSClient

	clusterNetworkConfig *cluster.NetworkConfig
}

// New creates a new CloudProvider with injected dependencies
func New(
	instanceTypeProvider *instancetype.Provider,
	instanceProvider *instance.Provider,
	recorder events.Recorder,
	kubeClient client.Client,
	imageFamilyProvider *imagefamily.Provider,
	securityGroupProvider *securitygroup.Provider,
	vswitchProvider *vswitch.Provider,
	instanceProfileProvider *instanceprofile.Provider,
	pricingProvider *pricing.Provider,
	launchTemplateProvider *launchtemplate.Provider,
	bootstrapProvider *bootstrap.Provider,
	networkConfig *cluster.NetworkConfig,
) *CloudProvider {
	return &CloudProvider{
		kubeClient:              kubeClient,
		instanceProvider:        instanceProvider,
		instanceTypeProvider:    instanceTypeProvider,
		imageFamilyProvider:     imageFamilyProvider,
		vswitchProvider:         vswitchProvider,
		securityGroupProvider:   securityGroupProvider,
		pricingProvider:         pricingProvider,
		launchTemplateProvider:  launchTemplateProvider,
		bootstrapProvider:       bootstrapProvider,
		instanceProfileProvider: instanceProfileProvider,
		clusterNetworkConfig:    networkConfig,
	}
}

const (
	ImageDrift         cloudprovider.DriftReason = "ImageDrift"
	VSwitchDrift       cloudprovider.DriftReason = "VSwitchDrift"
	SecurityGroupDrift cloudprovider.DriftReason = "SecurityGroupDrift"
	NodeClassDrift     cloudprovider.DriftReason = "NodeClassDrift"
)

const (
	ResourcePodsForExclusiveEniEnabled corev1.ResourceName = "alibabacloud.com/exclusive-eni"
	DefaultPodsLimit                                       = 110

	evictionSignalMemoryAvailable       = "memory.available"
	evictionSignalNodeFSAvailable       = "nodefs.available"
	defaultKubeReservedEphemeralStorage = "1Gi"
	defaultEvictionNodeFSAvailablePct   = 10.0
)

// Create creates a new instance for the given NodeClaim.
//
// # Karpenter contract (upstream: cloudprovider/types.go)
//
//   - Return cloudprovider.NewNodeClassNotReadyError() when the NodeClass is not ready.
//     Karpenter treats this as a non-fatal signal and retries; any other error is treated
//     as a hard failure.
//   - Return cloudprovider.NewCreateError() with a reason/message for structured failures
//     (e.g. quota exhaustion, unsupported config) so the event is surfaced on the NodeClaim.
//   - The returned NodeClaim must have Labels populated (at minimum topology.kubernetes.io/zone,
//     node.kubernetes.io/instance-type, karpenter.sh/capacity-type, kubernetes.io/arch, kubernetes.io/os)
//     because Karpenter core reads those labels to build NodePool scheduling constraints.
//   - Set the NodeClass hash annotation (v1alpha1.AnnotationECSNodeClassHash) on the returned
//     NodeClaim so that IsDrifted can detect config changes.
func (c *CloudProvider) Create(ctx context.Context, nodeClaim *coreapis.NodeClaim) (*coreapis.NodeClaim, error) {
	// 1. Get ECSNodeClass from NodeClassRef
	nodeClass := &v1alpha1.ECSNodeClass{}
	if err := c.kubeClient.Get(ctx, client.ObjectKey{
		Name: nodeClaim.Spec.NodeClassRef.Name,
	}, nodeClass); err != nil {
		return nil, fmt.Errorf("failed to get nodeclass %s: %w", nodeClaim.Spec.NodeClassRef.Name, err)
	}

	// 2. Verify NodeClass is ready
	nodeClassReady := nodeClass.StatusConditions().Get(status.ConditionReady)
	if nodeClassReady.IsFalse() {
		return nil, cloudprovider.NewNodeClassNotReadyError(fmt.Errorf("node class is not ready: %s", nodeClassReady.Message))
	}
	if nodeClassReady.IsUnknown() {
		return nil, cloudprovider.NewCreateError(fmt.Errorf("resolving nodeclass readiness, nodeclass is in Ready=Unknown: %s", nodeClassReady.Message), "NodeClassReadinessUnknown", "NodeClass is in Ready=Unknown")
	}

	// 3. Get instance types that match requirements
	instanceTypes, err := c.instanceTypeProvider.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list instance types: %w", err)
	}

	// Filter instance types by NodeClaim requirements
	filteredTypes := c.filterInstanceTypesByRequirements(ctx, instanceTypes, nodeClaim.Spec.Requirements)
	if len(filteredTypes) == 0 {
		return nil, fmt.Errorf("no instance types match the requirements")
	}
	// createInstanceWithRetry launches the first type that succeeds, so try the smallest first.
	filteredTypes = sortInstanceTypesForLaunch(filteredTypes)

	// 4. Resolve images from NodeClass
	images := nodeClass.Status.Images
	if len(images) == 0 {
		return nil, fmt.Errorf("no images available in nodeclass status")
	}

	// 5. Get VSwitches from NodeClass status, filtered by zone requirements
	vswitches := filterVSwitchesByZones(nodeClass.Status.VSwitches, zonesFromRequirements(nodeClaim.Spec.Requirements))
	if len(vswitches) == 0 {
		return nil, fmt.Errorf("no vswitches available matching the zone requirements")
	}

	// 6. Get SecurityGroups from NodeClass status
	securityGroups := nodeClass.Status.SecurityGroups
	if len(securityGroups) == 0 {
		return nil, fmt.Errorf("no security groups available in nodeclass status")
	}

	// 7. Generate UserData using bootstrap provider
	bootstrapOpts := bootstrap.BootstrapOptions{
		ClusterType:     determineClusterType(nodeClass),
		ClusterID:       nodeClass.Spec.ClusterID,
		ClusterName:     nodeClass.Spec.ClusterName,
		ClusterEndpoint: nodeClass.Spec.ClusterEndpoint,
		NodeName:        nodeClaim.Name,
		KubeletConfig:   convertKubeletConfigToBootstrap(nodeClass.Spec.Kubelet),
		Labels:          nodeClaim.Labels,
		Taints:          convertToCoreTaints(nodeClaim.Spec.Taints),
		CustomUserData:  lo.ToPtr(getCustomUserData(nodeClass)),
	}

	userData, err := c.bootstrapProvider.GenerateUserData(ctx, bootstrapOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to generate user data: %w", err)
	}

	// 8. Build tags for the instance
	tags := BuildInstanceTags(nodeClaim, nodeClass)

	// 9. Create instance using instance provider
	instanceID, err := c.createInstanceWithRetry(ctx, nodeClaim, nodeClass, filteredTypes, images, vswitches, securityGroups, userData, tags)
	if err != nil {
		return nil, fmt.Errorf("failed to create instance: %w", err)
	}

	// 10. Get the created instance details
	inst, err := c.instanceProvider.Get(ctx, instanceID, false)
	if err != nil {
		return nil, fmt.Errorf("failed to get created instance: %w", err)
	}

	// 11. Convert instance to NodeClaim
	createdNodeClaim := c.convertInstanceToNodeClaim(ctx, inst, nodeClaim, filteredTypes, nodeClass)

	// 12. Set NodeClass hash annotation for drift detection
	hash := calculateNodeClassHash(nodeClass)
	setNodeClassHashAnnotation(createdNodeClaim, hash)

	return createdNodeClaim, nil
}

// Delete terminates the cloud instance backing the given NodeClaim.
//
// # Karpenter contract (upstream: cloudprovider/types.go)
//
//   - Return cloudprovider.NewNodeClaimNotFoundError() when the instance is already gone.
//     Karpenter keeps retrying Delete until it receives this error, so returning nil when
//     the instance does not exist will cause an infinite retry loop.
//   - Return nil only after deletion has been successfully *triggered* (not necessarily
//     completed); Karpenter will confirm via Get/List once the node disappears.
func (c *CloudProvider) Delete(ctx context.Context, nodeClaim *coreapis.NodeClaim) error {
	log.FromContext(ctx).Info("CloudProvider.Delete called", "nodeClaimName", nodeClaim.Name, "providerID", nodeClaim.Status.ProviderID)

	// 提取 instanceID 从 ProviderID
	// ProviderID 格式: cn-hangzhou.i-xxxxx
	instanceID := fromProviderID(nodeClaim.Status.ProviderID)
	if instanceID == "" {
		// 如果无法从ProviderID提取instanceID，记录警告日志并返回nil（视为成功删除）
		log.FromContext(ctx).Info("Invalid providerID, treating as successful deletion", "providerID", nodeClaim.Status.ProviderID)
		return nil
	}

	log.FromContext(ctx).Info("Extracted instanceID from providerID", "instanceID", instanceID, "providerID", nodeClaim.Status.ProviderID)

	// 调用已实现的 instanceProvider.Delete()
	err := c.instanceProvider.Delete(ctx, instanceID)
	if err != nil {
		return err
	}

	log.FromContext(ctx).Info("Successfully deleted instance", "instanceID", instanceID)
	return nil
}

// Get retrieves the current state of the instance
func (c *CloudProvider) Get(ctx context.Context, providerID string) (*coreapis.NodeClaim, error) {
	// Extract instanceID from ProviderID
	instanceID := fromProviderID(providerID)
	if instanceID == "" {
		return nil, fmt.Errorf("invalid providerID: %s", providerID)
	}

	// Get instance from provider with caching
	inst, err := c.instanceProvider.Get(ctx, instanceID, false)
	if err != nil {
		return nil, err
	}

	// Get all instance types to look up capacity
	instanceTypes, err := c.instanceTypeProvider.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list instance types: %w", err)
	}

	// Find matching instance type for capacity information
	var capacity corev1.ResourceList
	var allocatable corev1.ResourceList
	var matchedIT *instancetype.InstanceType
	nodeClass := c.resolveNodeClassFromInstance(ctx, inst)
	for _, it := range instanceTypes {
		if it.Name == inst.InstanceType {
			var err error
			matchedIT = it
			capacity, allocatable, err = c.calculateCapacityAndAllocatable(ctx, it, nodeClass)
			if err != nil {
				return nil, err
			}
			break
		}
	}

	// Parse launch time
	launchTime := parseLaunchTime(ctx, inst.InstanceID, inst.CreationTime)

	// Create NodeClaim from instance
	nodeClaim := &coreapis.NodeClaim{}
	nodeClaim.Name = inst.InstanceID
	nodeClaim.Labels = instanceLabelsFromInstance(inst, matchedIT)
	nodeClaim.CreationTimestamp = metav1.Time{Time: launchTime}

	// Set Status
	nodeClaim.Status.ProviderID = fmt.Sprintf("%s.%s", inst.Region, inst.InstanceID)
	nodeClaim.Status.Capacity = capacity
	nodeClaim.Status.Allocatable = allocatable
	nodeClaim.Status.ImageID = inst.ImageID

	return nodeClaim, nil
}

// List retrieves all instances managed by Karpenter
func (c *CloudProvider) List(ctx context.Context) ([]*coreapis.NodeClaim, error) {
	// List all Karpenter-managed instances
	tags := map[string]string{
		v1alpha1.TagManagedBy: v1alpha1.TagManagedByValue,
	}

	instances, err := c.instanceProvider.List(ctx, tags)
	if err != nil {
		return nil, err
	}

	// Pre-load instance types for capacity lookup
	instanceTypes, err := c.instanceTypeProvider.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list instance types: %w", err)
	}

	// Build instance type map for faster lookup
	instanceTypeMap := make(map[string]*instancetype.InstanceType)
	for _, it := range instanceTypes {
		instanceTypeMap[it.Name] = it
	}

	// Convert all instances to NodeClaims
	nodeClassCache := make(map[string]*v1alpha1.ECSNodeClass)
	nodeClaims := make([]*coreapis.NodeClaim, 0, len(instances))
	for _, inst := range instances {
		// Find instance type capacity
		var capacity corev1.ResourceList
		var allocatable corev1.ResourceList
		matchedIT := instanceTypeMap[inst.InstanceType]
		if matchedIT != nil {
			var nodeClass *v1alpha1.ECSNodeClass
			if nodePoolName := inst.Tags[v1alpha1.TagNodePool]; nodePoolName != "" {
				if cached, ok := nodeClassCache[nodePoolName]; ok {
					nodeClass = cached
				} else {
					nodeClass = c.resolveNodeClassFromInstance(ctx, inst)
					nodeClassCache[nodePoolName] = nodeClass
				}
			}
			// Ignore error here, just skip if calculation fails
			capacity, allocatable, _ = c.calculateCapacityAndAllocatable(ctx, matchedIT, nodeClass)
		}

		// Parse launch time
		launchTime := parseLaunchTime(ctx, inst.InstanceID, inst.CreationTime)

		// Create NodeClaim
		nodeClaim := &coreapis.NodeClaim{}
		nodeClaim.Name = inst.InstanceID
		nodeClaim.Labels = instanceLabelsFromInstance(inst, matchedIT)
		nodeClaim.CreationTimestamp = metav1.Time{Time: launchTime}

		// Set Status
		nodeClaim.Status.ProviderID = fmt.Sprintf("%s.%s", inst.Region, inst.InstanceID)
		nodeClaim.Status.Capacity = capacity
		nodeClaim.Status.Allocatable = allocatable
		nodeClaim.Status.ImageID = inst.ImageID

		nodeClaims = append(nodeClaims, nodeClaim)
	}

	return nodeClaims, nil
}

// GetInstanceTypes returns instance types supported by this provider for the given NodePool.
//
// # Karpenter contract (upstream: cloudprovider/types.go, controllers/nodeclaim/disruption/drift.go)
//
// ## Offerings must include temporarily-unavailable entries (Available: false)
//
// The drift controller calls GetInstanceTypes() every 30 min (starting 1 h after node creation)
// and runs instanceTypeNotFound(), which checks:
//
//  1. Is the node's instance type present in the returned list?  (lo.Find by name)
//  2. Does any Offering match the node's (zone, capacityType) labels?  (Offerings.HasCompatible)
//
// HasCompatible does NOT filter by Offering.Available — it only checks requirements.
// Therefore: if zone inventory drops to zero and we omit the offering entirely, the drift
// controller sees "no compatible offering" and marks the node as InstanceTypeNotFound,
// triggering an unnecessary replacement.
//
// Correct behaviour: always emit an Offering for every known (zone, capacityType) combination,
// even when inventory is zero. Set Offering.Available = false for out-of-stock combinations.
//
// Callers that create NEW nodes use Offerings.Available() to filter — they correctly skip
// Available=false offerings. Only drift detection uses HasCompatible, which must find them.
//
// ## Offering.Available controls scheduling, not drift
//
//   - Scheduling path: Offerings.Available().HasCompatible(req) — needs Available=true.
//   - Drift path:      Offerings.HasCompatible(req)             — ignores Available.
//   - Price sort:      also filters by Available=true (cloudprovider/types.go:228).
//
// ## InstanceType.Requirements must cover all known zones and capacity types
//
// Requirements on the InstanceType struct are used as a pre-filter by the scheduler.
// They should be built from ALL offerings (including Available=false ones) so that the
// scheduler does not silently exclude an instance type from the result set during drift checks.
func (c *CloudProvider) GetInstanceTypes(ctx context.Context, nodePool *coreapis.NodePool) ([]*cloudprovider.InstanceType, error) {
	logger := log.FromContext(ctx)

	// 1. Get NodeClass from NodePool
	nodeClass := &v1alpha1.ECSNodeClass{}
	if err := c.kubeClient.Get(ctx, client.ObjectKey{
		Name: nodePool.Spec.Template.Spec.NodeClassRef.Name,
	}, nodeClass); err != nil {
		return nil, fmt.Errorf("failed to get nodeclass: %w", err)
	}

	// 2. Verify NodeClass is ready
	nodeClassReady := nodeClass.StatusConditions().Get(status.ConditionReady)
	if nodeClassReady.IsFalse() {
		return nil, cloudprovider.NewNodeClassNotReadyError(fmt.Errorf("node class is not ready: %s", nodeClassReady.Message))
	}
	if nodeClassReady.IsUnknown() {
		return nil, cloudprovider.NewCreateError(fmt.Errorf("resolving nodeclass readiness, nodeclass is in Ready=Unknown: %s", nodeClassReady.Message), "NodeClassReadinessUnknown", "NodeClass is in Ready=Unknown")
	}

	// 3. DEFENSIVE CHECK: Verify VSwitches are populated
	// This catches the race condition where NodeClass is marked Ready but status has not been fully populated.
	// Without this check, we proceed with empty availableZones, resulting in 0 offerings for all instance types.
	if len(nodeClass.Status.VSwitches) == 0 {
		logger.Error(nil, "NodeClass is marked Ready but has no VSwitches - status not fully populated",
			"nodeClass", nodeClass.Name,
			"nodePool", nodePool.Name)
		return nil, cloudprovider.NewNodeClassNotReadyError(fmt.Errorf("nodeclass %s has no vswitches - status not ready", nodeClass.Name))
	}
	// 4. Get all instance types
	instanceTypes, err := c.instanceTypeProvider.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list instance types: %w", err)
	}

	// Log total instance types found (only at debug level)
	logger.V(1).Info("Found instance types", "count", len(instanceTypes))

	// 4. Filter by NodePool requirements
	filteredTypes := c.filterInstanceTypesByRequirements(
		ctx,
		instanceTypes,
		nodePool.Spec.Template.Spec.Requirements,
	)

	// Log filtered instance types (only at debug level)
	logger.V(1).Info("Filtered instance types", "count", len(filteredTypes))

	// 5. Filter by availability zones (from VSwitches)
	availableZones := make(map[string]bool)
	for _, vs := range nodeClass.Status.VSwitches {
		// Support both Zone and ZoneID fields
		zoneID := vs.ZoneID
		if zoneID == "" {
			zoneID = vs.Zone
		}
		availableZones[zoneID] = true
	}

	// Log available zones (only at debug level)
	logger.V(1).Info("Available zones", "zones", availableZones)

	// 6. Update pricing information (if methods exist)
	// Note: Pricing provider may not have these exact methods, skip for now

	// 7. Convert to core InstanceType format
	coreInstanceTypes := make([]*cloudprovider.InstanceType, 0, len(filteredTypes))
	for _, it := range filteredTypes {
		// Validate instance type has required fields
		if it.CPU == nil || it.Memory == nil {
			logger.V(1).Info("Skipping instance type with nil CPU or Memory", "instanceType", it.Name)
			continue
		}

		capacity, overhead, err := c.calculateCapacityAndOverhead(ctx, it, nodeClass)
		if err != nil {
			logger.Error(err, "failed to calculate capacity", "instanceType", it.Name)
			continue
		}

		// Create one offering per (zone, capacityType) combination.
		// Offerings are created for ALL known capacity types in each configured zone, including
		// temporarily-unavailable ones (Available=false). This prevents the karpenter drift
		// controller from falsely evicting running nodes when zone inventory drops to zero:
		// HasCompatible() finds the offering regardless of Available; the scheduler uses
		// Offerings.Available() and therefore only places NEW pods on Available=true offerings.
		offerings := make(cloudprovider.Offerings, 0)
		for zoneID, zoneInfo := range it.Zones {
			if !availableZones[zoneID] {
				continue // zone not configured in NodeClass VSwitches — always skip
			}
			// Build per-capacity-type availability: KnownCapacityTypes drives the offering set;
			// CapacityTypes (subset) marks which ones currently have stock.
			capTypeAvailability := make(map[string]bool)
			for _, ct := range zoneInfo.KnownCapacityTypes {
				capTypeAvailability[ct] = false // default: no current stock
			}
			for _, ct := range zoneInfo.CapacityTypes {
				capTypeAvailability[ct] = true // has stock
			}
			for capType, isAvailable := range capTypeAvailability {
				offerings = append(offerings, &cloudprovider.Offering{
					Requirements: scheduling.NewRequirements(
						scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zoneID),
						scheduling.NewRequirement(coreapis.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, capType),
					),
					Price:     0.0, // Pricing not implemented yet
					Available: isAvailable,
				})
			}
		}
		// Skip instance types that have no offerings at all in the configured zones
		// (e.g. NodeClass has no VSwitches, or the instance type is truly unknown here).
		if len(offerings) == 0 {
			logger.V(1).Info("Instance type has no offerings in specified zones",
				"instanceType", it.Name,
				"instanceZones", it.Zones,
				"availableZones", availableZones)
			continue
		}

		// Log instance type with available offerings (only at debug level)
		logger.V(1).Info("Instance type with available offerings",
			"instanceType", it.Name,
			"offerings", len(offerings))

		// Collect unique zones and capacity types across all offerings for InstanceType-level Requirements.
		offeringZones := lo.Keys(lo.SliceToMap(offerings, func(o *cloudprovider.Offering) (string, struct{}) {
			return o.Requirements.Get(corev1.LabelTopologyZone).Any(), struct{}{}
		}))
		offeringCapTypes := lo.Keys(lo.SliceToMap(offerings, func(o *cloudprovider.Offering) (string, struct{}) {
			return o.Requirements.Get(coreapis.CapacityTypeLabelKey).Any(), struct{}{}
		}))

		// Create core InstanceType with fully-populated Requirements.
		// Requirements are required for Karpenter's scheduling logic (arch, OS, zone, capacity-type filtering).
		coreIT := &cloudprovider.InstanceType{
			Name:         it.Name,
			Capacity:     capacity,
			Offerings:    offerings,
			Requirements: buildInstanceTypeRequirements(it, options.FromContext(ctx).Region, offeringZones, offeringCapTypes),
			Overhead:     overhead,
		}

		coreInstanceTypes = append(coreInstanceTypes, coreIT)
	}

	if len(coreInstanceTypes) == 0 {
		// Log detailed information when no instance types are available (only at debug level)
		logger.V(1).Info("No instance types available after filtering",
			"totalInstanceTypes", len(instanceTypes),
			"filteredInstanceTypes", len(filteredTypes),
			"availableZones", availableZones)
		return nil, fmt.Errorf("no instance types available matching requirements")
	}

	// Log final result (only at debug level)
	logger.V(1).Info("Returning instance types", "count", len(coreInstanceTypes))

	return coreInstanceTypes, nil
}

func buildInstanceTypeRequirements(it *instancetype.InstanceType, region string, zones, capacityTypes []string) scheduling.Requirements {
	requirements := scheduling.NewRequirements(
		scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, it.Name),
		scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, ecsArchToKubernetesArch(it.Architecture)),
		scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, string(corev1.Linux)),
		scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, region),
		scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zones...),
		scheduling.NewRequirement(coreapis.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, capacityTypes...),
	)
	for key, value := range instancetype.ResolvedLabels(it) {
		requirements.Add(scheduling.NewRequirement(key, corev1.NodeSelectorOpIn, value))
	}
	return requirements
}

// RepairPolicies returns the repair policies for Alibaba Cloud nodes
func (c *CloudProvider) RepairPolicies() []cloudprovider.RepairPolicy {
	// For Alibaba Cloud, we don't have specific repair policies yet
	// Return an empty slice for now
	return []cloudprovider.RepairPolicy{}
}

// GetSupportedNodeClasses returns the CloudProvider NodeClass that implements status.Object
func (c *CloudProvider) GetSupportedNodeClasses() []status.Object {
	return []status.Object{&v1alpha1.ECSNodeClass{}}
}

// Name returns the CloudProvider implementation name.
func (c *CloudProvider) Name() string {
	return "alibabacloud"
}

// IsDrifted reports whether the running node has drifted from its desired configuration.
//
// # Karpenter contract (upstream: controllers/nodeclaim/disruption/drift.go)
//
// ## Call order
//
// The drift controller calls static checks first (NodePool hash, Requirements), then calls
// GetInstanceTypes() + instanceTypeNotFound(), and finally calls IsDrifted() here.
// IsDrifted is NOT called when the instance type can no longer be found in GetInstanceTypes(),
// so provider-level drift checks run only for nodes whose instance type is still known.
//
// ## Return value semantics
//
//   - Return ("", nil):        node is not drifted — drift condition is cleared.
//   - Return (reason, nil):    node is drifted for reason — drift condition is set and the
//     node becomes a disruption candidate.
//   - Return ("", err):        transient error — drift condition unchanged, reconciler retries.
//
// ## What to check here vs. in GetInstanceTypes
//
// IsDrifted should cover cloud-provider-specific config drift (image, vSwitch, security group,
// NodeClass hash). Instance-type availability drift is handled upstream via instanceTypeNotFound;
// do not duplicate it here. Duplicating it risks false positives when inventory is temporarily
// zero (the upstream check is guarded by a 1-hour delay + 30-min cache; this one is not).
//
// ## Reconcile frequency
//
// The drift reconciler re-queues every 5 minutes, so IsDrifted is called frequently.
// Avoid expensive or rate-limited API calls on the hot path; cache where possible.
func (c *CloudProvider) IsDrifted(ctx context.Context, nodeClaim *coreapis.NodeClaim) (cloudprovider.DriftReason, error) {
	// 1. Get NodeClass
	nodeClass := &v1alpha1.ECSNodeClass{}
	if err := c.kubeClient.Get(ctx, client.ObjectKey{
		Name: nodeClaim.Spec.NodeClassRef.Name,
	}, nodeClass); err != nil {
		return "", fmt.Errorf("failed to get nodeclass: %w", err)
	}

	// 2. Get instance details
	instanceID := fromProviderID(nodeClaim.Status.ProviderID)
	if instanceID == "" {
		return "", fmt.Errorf("invalid providerID: %s", nodeClaim.Status.ProviderID)
	}

	inst, err := c.instanceProvider.Get(ctx, instanceID, false)
	if err != nil {
		return "", fmt.Errorf("failed to get instance: %w", err)
	}

	// 3. Check NodeClass hash (most important drift detection)
	currentHash := calculateNodeClassHash(nodeClass)
	annotatedHash := ""
	if nodeClaim.Annotations != nil {
		annotatedHash = nodeClaim.Annotations[v1alpha1.AnnotationECSNodeClassHash]
	}

	if currentHash != annotatedHash {
		return NodeClassDrift, nil
	}

	// 4. Check if image is still in allowed list
	if !isImageAllowed(inst.ImageID, nodeClass.Status.Images) {
		return ImageDrift, nil
	}

	if !isVSwitchAllowed(inst.VSwitchID, nodeClass.Status.VSwitches) {
		return VSwitchDrift, nil
	}

	if !isSecurityGroupAllowed(inst.SecurityGroupIDs, nodeClass.Status.SecurityGroups) {
		return SecurityGroupDrift, nil
	}

	return "", nil
}

// fromProviderID extracts the instance ID from a provider ID
// Provider ID format: region.instance-id
// Example: cn-hangzhou.i-bp1abc123
func fromProviderID(providerID string) string {
	if providerID == "" {
		return ""
	}

	// Split by '.'
	parts := strings.Split(providerID, ".")

	// Check if we have enough parts
	// Expected format: region.instance-id, at lease 2 parts
	if len(parts) < 2 {
		return ""
	}

	// Return the last part which is the instance ID
	instanceID := parts[len(parts)-1]
	return instanceID
}

// Helper functions for Create

func determineClusterType(nodeClass *v1alpha1.ECSNodeClass) bootstrap.ClusterType {
	if nodeClass.Spec.ClusterID != "" {
		return bootstrap.ACKClusterType
	}
	return bootstrap.KubeadmClusterType
}

func convertToCoreTaints(taints []corev1.Taint) []corev1.Taint {
	return taints
}

func getCustomUserData(nodeClass *v1alpha1.ECSNodeClass) string {
	if nodeClass.Spec.UserData != nil {
		return *nodeClass.Spec.UserData
	}
	return ""
}

// ecsArchToKubernetesArch maps ECS CpuArchitecture values to Kubernetes arch label values.
// ECS returns "X86" for x86_64 and "ARM" or "ARM64" for AArch64.
func ecsArchToKubernetesArch(ecsArch string) string {
	return ecsutil.KubeArchitecture(ecsArch)
}

func BuildInstanceTags(nodeClaim *coreapis.NodeClaim, nodeClass *v1alpha1.ECSNodeClass) map[string]string {
	tags := make(map[string]string)

	// Layer 1: management tags — always present, required for List() tag filter
	tags[v1alpha1.TagManagedBy] = v1alpha1.TagManagedByValue
	if nodeClass.Spec.ClusterID != "" {
		tags[v1alpha1.TagClusterID] = nodeClass.Spec.ClusterID
	}

	// Layer 2: traceability tags — values are K8s labels we wrote ourselves, always valid
	if v, ok := nodeClaim.Labels[coreapis.NodePoolLabelKey]; ok {
		tags[v1alpha1.TagNodePool] = v
	}
	if nodeClaim.Name != "" {
		tags[v1alpha1.TagNodeClaim] = nodeClaim.Name
	}

	// Layer 3: user-defined tags — highest priority, may override layers 1 and 2
	for k, v := range nodeClass.Spec.Tags {
		tags[k] = v
	}

	return tags
}

// resolveArchitecture returns the Kubernetes arch label value for a discovered
// instance. It prefers the authoritative CpuArchitecture obtained from ECS
// DescribeInstanceTypes (carried on the matched InstanceType), because
// DescribeInstances itself does not return CpuArchitecture. It only falls back
// to the instance-type-name heuristic when the authoritative value is missing
// (e.g. the instance type is no longer offered / not in the cache).
func resolveArchitecture(inst *instance.Instance, it *instancetype.InstanceType) string {
	if it != nil && it.Architecture != "" {
		return ecsutil.KubeArchitecture(it.Architecture)
	}
	return ecsutil.ArchitectureFromInstanceType(inst.InstanceType)
}

// instanceLabelsFromInstance builds K8s NodeClaim labels from a discovered ECS instance.
// It never mirrors raw ECS tags as K8s labels — ECS tag values can contain characters
// that K8s rejects (colons, slashes, @). Only values we control are trusted.
func instanceLabelsFromInstance(inst *instance.Instance, it *instancetype.InstanceType) map[string]string {
	labels := map[string]string{
		corev1.LabelTopologyRegion:     inst.Region,
		corev1.LabelTopologyZone:       inst.Zone,
		v1alpha1.LabelCapacityType:     inst.CapacityType,
		corev1.LabelArchStable:         resolveArchitecture(inst, it),
		corev1.LabelOSStable:           "linux",
		corev1.LabelInstanceTypeStable: inst.InstanceType,
	}
	// Authoritative attributes come from the matched InstanceType (DescribeInstanceTypes),
	// the same source buildInstanceTypeRequirements uses, so planning requirements and
	// returned labels stay consistent.
	for key, value := range instancetype.ResolvedLabels(it) {
		labels[key] = value
	}
	// Fallback for instances whose type is no longer offered: DescribeInstances carries
	// CPU, memory, GPU spec and GPU amount. GPU memory is not returned by DescribeInstances,
	// so it is never fabricated here. Authoritative values above always win.
	for key, value := range map[string]string{
		v1alpha1.LabelInstanceCPU:      quantityLabelValue(inst.CPU),
		v1alpha1.LabelInstanceMemory:   quantityLabelValueMiB(inst.Memory),
		v1alpha1.LabelInstanceGPUName:  v1alpha1.NormalizeLabelValue(inst.GPUSpec),
		v1alpha1.LabelInstanceGPUCount: quantityLabelValue(inst.GPU),
	} {
		if value != "" {
			if _, ok := labels[key]; !ok {
				labels[key] = value
			}
		}
	}
	// Restore NodePool label from the tag we wrote in buildInstanceTags (value is always valid)
	if v, ok := inst.Tags[v1alpha1.TagNodePool]; ok {
		labels[coreapis.NodePoolLabelKey] = v
	}
	return labels
}

func quantityLabelValue(q resource.Quantity) string {
	if q.Sign() <= 0 {
		return ""
	}
	return fmt.Sprint(q.Value())
}

func quantityLabelValueMiB(q resource.Quantity) string {
	if q.Sign() <= 0 {
		return ""
	}
	return fmt.Sprint(q.Value() / (1024 * 1024))
}

// capacityTypeFromRequirements returns "spot" when the NodeClaim requirements include
// karpenter.sh/capacity-type In [spot], otherwise returns "on-demand".
func capacityTypeFromRequirements(reqs []coreapis.NodeSelectorRequirementWithMinValues) string {
	for _, req := range reqs {
		if req.Key == v1alpha1.LabelCapacityType && req.Operator == corev1.NodeSelectorOpIn {
			for _, v := range req.Values {
				if v == v1alpha1.CapacityTypeSpot {
					return v1alpha1.CapacityTypeSpot
				}
			}
		}
	}
	return v1alpha1.CapacityTypeOnDemand
}

// zonesFromRequirements extracts the allowed zones from a NodeClaim's requirements.
// Returns nil when no topology.kubernetes.io/zone requirement is present (meaning any zone is allowed).
func zonesFromRequirements(requirements []coreapis.NodeSelectorRequirementWithMinValues) []string {
	for _, req := range requirements {
		if req.Key == corev1.LabelTopologyZone && req.Operator == corev1.NodeSelectorOpIn {
			return req.Values
		}
	}
	return nil
}

// filterVSwitchesByZones returns only the vswitches whose zone matches one of the allowed zones.
// When allowedZones is nil (no zone requirement), all vswitches are returned unchanged.
func filterVSwitchesByZones(vswitches []v1alpha1.VSwitch, allowedZones []string) []v1alpha1.VSwitch {
	if len(allowedZones) == 0 {
		return vswitches
	}
	allowed := make(map[string]struct{}, len(allowedZones))
	for _, z := range allowedZones {
		allowed[z] = struct{}{}
	}
	var filtered []v1alpha1.VSwitch
	for _, vs := range vswitches {
		zone := vs.ZoneID
		if zone == "" {
			zone = vs.Zone
		}
		if _, ok := allowed[zone]; ok {
			filtered = append(filtered, vs)
		}
	}
	return filtered
}

// filterInstanceTypesByRequirements converts Karpenter requirements to instancetype requirements and filters
func (c *CloudProvider) filterInstanceTypesByRequirements(ctx context.Context, instanceTypes []*instancetype.InstanceType, requirements []coreapis.NodeSelectorRequirementWithMinValues) []*instancetype.InstanceType {
	// Convert Karpenter requirements to instancetype requirements
	var itRequirements []instancetype.InstanceTypeRequirement
	for _, req := range requirements {
		// Convert operator
		var operator instancetype.InstanceTypeOperator
		switch req.Operator {
		case corev1.NodeSelectorOpIn:
			operator = instancetype.InstanceTypeOperatorIn
		case corev1.NodeSelectorOpNotIn:
			operator = instancetype.InstanceTypeOperatorNotIn
		case corev1.NodeSelectorOpExists:
			operator = instancetype.InstanceTypeOperatorExists
		case corev1.NodeSelectorOpDoesNotExist:
			operator = instancetype.InstanceTypeOperatorDoesNotExist
		default:
			// Unknown operator, skip this requirement
			continue
		}

		itRequirements = append(itRequirements, instancetype.InstanceTypeRequirement{
			Key:      req.Key,
			Operator: operator,
			Values:   req.Values,
		})
	}

	// Use instancetype.Provider.Filter for filtering
	return c.instanceTypeProvider.Filter(ctx, instanceTypes, itRequirements)
}

func (c *CloudProvider) createInstanceWithRetry(ctx context.Context, nodeClaim *coreapis.NodeClaim, nodeClass *v1alpha1.ECSNodeClass, instanceTypes []*instancetype.InstanceType, images []v1alpha1.Image, vswitches []v1alpha1.VSwitch, securityGroups []v1alpha1.SecurityGroup, userData string, tags map[string]string) (string, error) {
	if len(instanceTypes) == 0 || len(images) == 0 || len(vswitches) == 0 || len(securityGroups) == 0 {
		return "", fmt.Errorf("missing required parameters for instance creation")
	}

	ramRoleName, err := validateRAMRoleForCreate(nodeClass)
	if err != nil {
		return "", err
	}
	disks, err := v1alpha1.NormalizeDisks(nodeClass.Spec)
	if err != nil {
		return "", err
	}

	securityGroupIDs := make([]string, 0, len(securityGroups))
	for _, securityGroup := range securityGroups {
		securityGroupIDs = append(securityGroupIDs, securityGroup.ID)
	}
	securityGroupIDs = securitygroups.NormalizeIDs(securityGroupIDs)

	// Derive capacity type from NodeClaim requirements (karpenter.sh/capacity-type),
	// then translate it into the ECS SpotStrategy request parameter. Both steps are
	// centralized in pkg/utils/ecs so the spot semantics stay consistent everywhere.
	capacityType := capacityTypeFromRequirements(nodeClaim.Spec.Requirements)

	// Build data disks once (independent of instance type).
	var dataDisks []instance.DataDisk
	if len(disks.DataDisks) > 0 {
		dataDisks = make([]instance.DataDisk, 0, len(disks.DataDisks))
		for _, disk := range disks.DataDisks {
			dataDisks = append(dataDisks, instance.DataDisk{
				Category:           disk.Category,
				Size:               disk.Size,
				Device:             disk.Device,
				PerformanceLevel:   disk.PerformanceLevel,
				Encrypted:          disk.Encrypted,
				KMSKeyID:           disk.KMSKeyID,
				SnapshotID:         disk.SnapshotID,
				DeleteWithInstance: disk.DeleteWithInstance,
			})
		}
	}

	// Outer loop: iterate instance types in Karpenter's priority order.
	// For each instance type, try all vSwitches (inner fallback). This mirrors
	// the upstream AWS provider behaviour — if the first instance type has no
	// capacity in any zone, we fall back to the next best fit rather than
	// failing the whole launch.
	logger := log.FromContext(ctx)
	var lastErr error
	for _, it := range instanceTypes {
		// Pick an image whose architecture matches this instance type. The
		// NodeClass may resolve images for multiple architectures; blindly
		// taking the first one can hand an arm64 instance an x86_64 image
		// (or vice versa), which ECS rejects. For single-arch NodeClasses
		// this is a no-op.
		image := selectImageForArchitecture(images, it.Architecture)

		baseOpts := instance.CreateOptions{
			InstanceType:     it.Name,
			ImageID:          image.ID,
			SecurityGroupIDs: securityGroupIDs,
			UserData:         userData,
			Tags:             tags,
			RAMRoleName:      ramRoleName,
			MetadataOptions:  convertMetadataOptions(nodeClass.Spec.MetadataOptions),
			SystemDisk: instance.SystemDisk{
				Category:         disks.SystemDisk.Category,
				Size:             disks.SystemDisk.Size,
				PerformanceLevel: disks.SystemDisk.PerformanceLevel,
				Encrypted:        disks.SystemDisk.Encrypted,
				KMSKeyID:         disks.SystemDisk.KMSKeyID,
			},
			InstanceStorePolicy: disks.InstanceStorePolicy,
			DataDisks:           dataDisks,
			SpotStrategy:        ecsutil.SpotStrategyForCapacityType(capacityType, nodeClass.Spec.SpotStrategy),
		}
		if capacityType == v1alpha1.CapacityTypeSpot && nodeClass.Spec.SpotPriceLimit != nil {
			baseOpts.SpotPriceLimit = *nodeClass.Spec.SpotPriceLimit
		}

		if c.clusterNetworkConfig != nil && c.clusterNetworkConfig.DualStack {
			one := int32(1)
			baseOpts.Ipv6AddressCount = &one
		}

		instanceID, err := vswitchFallbackCreate(ctx, baseOpts, vswitches, c.instanceProvider.Create)
		if err == nil {
			return instanceID, nil
		}

		if errors.IsInsufficientCapacityError(err) {
			logger.Info("instance type unavailable in all zones, trying next instance type",
				"instanceType", it.Name, "error", err)
			lastErr = err
			continue
		}
		// Non-capacity errors (parameter, permission, etc.) fail fast — retrying
		// a different instance type won't fix a bad parameter.
		return "", fmt.Errorf("failed to create instance: %w", err)
	}
	return "", fmt.Errorf("all instance types exhausted across all zones (%d types tried), last error: %w", len(instanceTypes), lastErr)
}

// sortInstanceTypesForLaunch returns a copy of instanceTypes ordered from smallest to largest:
// vCPU, then memory, then name. Karpenter core only passes types that fit the pending pods, and
// offerings do not carry real prices yet (Price is always 0), so size is the best cost signal.
// Without this, types were tried in DescribeInstanceTypes order, and a small pod could get a
// 16 vCPU node when the first small types were out of stock.
func sortInstanceTypesForLaunch(instanceTypes []*instancetype.InstanceType) []*instancetype.InstanceType {
	sorted := make([]*instancetype.InstanceType, len(instanceTypes))
	copy(sorted, instanceTypes)
	sort.SliceStable(sorted, func(i, j int) bool {
		if c := compareQuantity(sorted[i].CPU, sorted[j].CPU); c != 0 {
			return c < 0
		}
		if c := compareQuantity(sorted[i].Memory, sorted[j].Memory); c != 0 {
			return c < 0
		}
		return sorted[i].Name < sorted[j].Name
	})
	return sorted
}

// compareQuantity compares two quantities. A nil quantity (unknown size) sorts last.
func compareQuantity(a, b *resource.Quantity) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return a.Cmp(*b)
}

// vswitchFallbackCreate tries vswitches in order, falling back to the next on capacity or IP-exhaustion
// errors. Non-retryable errors cause an immediate return.
func vswitchFallbackCreate(ctx context.Context, baseOpts instance.CreateOptions, vswitches []v1alpha1.VSwitch, createFn func(context.Context, instance.CreateOptions) (string, error)) (string, error) {
	sorted := make([]v1alpha1.VSwitch, len(vswitches))
	copy(sorted, vswitches)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].AvailableIPAddressCount > sorted[j].AvailableIPAddressCount
	})

	var lastErr error
	for _, vsw := range sorted {
		opts := baseOpts
		opts.VSwitchID = vsw.ID
		instanceID, err := createFn(ctx, opts)
		if err == nil {
			return instanceID, nil
		}
		if errors.IsInsufficientCapacityError(err) {
			log.FromContext(ctx).Info("vSwitch capacity/IP exhausted, trying next",
				"vswitch", vsw.ID, "zone", vsw.Zone, "error", err)
			lastErr = err
			continue
		}
		return "", fmt.Errorf("failed to create instance: %w", err)
	}
	return "", fmt.Errorf("all vSwitches exhausted, last error: %w", lastErr)
}

func convertMetadataOptions(opts *v1alpha1.MetadataOptions) *instance.MetadataOptions {
	if opts == nil {
		return nil
	}
	converted := &instance.MetadataOptions{}
	if opts.HttpEndpoint != nil && *opts.HttpEndpoint != "" {
		endpoint := *opts.HttpEndpoint
		converted.HttpEndpoint = &endpoint
	}
	if opts.HttpTokens != "" {
		tokens := opts.HttpTokens
		converted.HttpTokens = &tokens
	}
	if opts.HttpPutResponseHopLimit != nil {
		hopLimit := *opts.HttpPutResponseHopLimit
		converted.HttpPutResponseHopLimit = &hopLimit
	}
	return converted
}

func validateRAMRoleForCreate(nodeClass *v1alpha1.ECSNodeClass) (string, error) {
	if nodeClass.Spec.Role == nil {
		return "", nil
	}
	if nodeClass.Status.RAMRole == nil {
		return "", fmt.Errorf("nodeclass status.ramRole is not resolved for spec.role %q", *nodeClass.Spec.Role)
	}
	if *nodeClass.Status.RAMRole != *nodeClass.Spec.Role {
		return "", fmt.Errorf("nodeclass status.ramRole %q does not match spec.role %q; status may be stale", *nodeClass.Status.RAMRole, *nodeClass.Spec.Role)
	}
	return *nodeClass.Status.RAMRole, nil
}

func (c *CloudProvider) convertInstanceToNodeClaim(ctx context.Context, inst *instance.Instance, original *coreapis.NodeClaim, instanceTypes []*instancetype.InstanceType, nodeClass *v1alpha1.ECSNodeClass) *coreapis.NodeClaim {
	// Find instance type info
	var capacity corev1.ResourceList
	var allocatable corev1.ResourceList
	var matchedIT *instancetype.InstanceType

	for _, it := range instanceTypes {
		if it.Name == inst.InstanceType {
			matchedIT = it
			capacity, allocatable, _ = c.calculateCapacityAndAllocatable(ctx, it, nodeClass)
			break
		}
	}

	// Copy original NodeClaim and update status
	nodeClaim := original.DeepCopy()
	nodeClaim.Status.ProviderID = fmt.Sprintf("%s.%s", inst.Region, inst.InstanceID)
	nodeClaim.Status.Capacity = capacity
	nodeClaim.Status.Allocatable = allocatable
	nodeClaim.Status.ImageID = inst.ImageID
	nodeClaim.Labels = instanceLabelsFromInstance(inst, matchedIT)
	return nodeClaim
}

// resolveNodeClassFromInstance resolves the ECSNodeClass associated with an instance
// through its NodePool tag. Returns nil when kubeClient is unavailable or the
// NodePool/ECSNodeClass cannot be found, allowing callers to fall back to defaults.
func (c *CloudProvider) resolveNodeClassFromInstance(ctx context.Context, inst *instance.Instance) *v1alpha1.ECSNodeClass {
	if c.kubeClient == nil || inst == nil {
		return nil
	}
	nodePoolName := inst.Tags[v1alpha1.TagNodePool]
	if nodePoolName == "" {
		return nil
	}
	nodePool := &coreapis.NodePool{}
	if err := c.kubeClient.Get(ctx, client.ObjectKey{Name: nodePoolName}, nodePool); err != nil {
		return nil
	}
	if nodePool.Spec.Template.Spec.NodeClassRef == nil || nodePool.Spec.Template.Spec.NodeClassRef.Name == "" {
		return nil
	}
	nodeClass := &v1alpha1.ECSNodeClass{}
	if err := c.kubeClient.Get(ctx, client.ObjectKey{Name: nodePool.Spec.Template.Spec.NodeClassRef.Name}, nodeClass); err != nil {
		return nil
	}
	return nodeClass
}

func setNodeClassHashAnnotation(nodeClaim *coreapis.NodeClaim, hash string) {
	if nodeClaim.Annotations == nil {
		nodeClaim.Annotations = make(map[string]string)
	}
	nodeClaim.Annotations[v1alpha1.AnnotationECSNodeClassHash] = hash
	nodeClaim.Annotations[v1alpha1.AnnotationECSNodeClassHashVersion] = "v1"
}

// convertKubeletConfigToBootstrap converts v1alpha1.KubeletConfiguration to bootstrap.KubeletConfiguration
func convertKubeletConfigToBootstrap(config *v1alpha1.KubeletConfiguration) *bootstrap.KubeletConfiguration {
	if config == nil {
		return nil
	}

	return &bootstrap.KubeletConfiguration{
		MaxPods:                     config.MaxPods,
		PodsPerCore:                 config.PodsPerCore,
		CPUCFSQuota:                 config.CPUCFSQuota,
		SystemReserved:              config.SystemReserved,
		KubeReserved:                config.KubeReserved,
		EvictionHard:                config.EvictionHard,
		EvictionSoft:                config.EvictionSoft,
		EvictionSoftGracePeriod:     config.EvictionSoftGracePeriod,
		EvictionMaxPodGracePeriod:   config.EvictionMaxPodGracePeriod,
		ImageGCHighThresholdPercent: config.ImageGCHighThresholdPercent,
		ImageGCLowThresholdPercent:  config.ImageGCLowThresholdPercent,
		ClusterDNS:                  config.ClusterDNS,
	}
}

// selectImageForArchitecture returns the first image whose architecture matches
// the target Kubernetes arch value ("amd64"/"arm64"). Image.Architecture holds
// the raw ECS API value (e.g. "x86_64"/"arm64"), so it is normalized through
// ecsutil.KubeArchitecture before comparison. If no image matches (e.g. the
// architecture field is empty on older resolved images), it falls back to the
// first image to preserve the previous behaviour.
func selectImageForArchitecture(images []v1alpha1.Image, targetArch string) v1alpha1.Image {
	for _, img := range images {
		if ecsutil.KubeArchitecture(img.Architecture) == targetArch {
			return img
		}
	}
	return images[0]
}

// Drift detection helper functions (from drift.go)

func isImageAllowed(imageID string, allowedImages []v1alpha1.Image) bool {
	for _, img := range allowedImages {
		if img.ID == imageID {
			return true
		}
	}
	return false
}

func isVSwitchAllowed(vswitchID string, allowedVSwitches []v1alpha1.VSwitch) bool {
	for _, vs := range allowedVSwitches {
		if vs.ID == vswitchID {
			return true
		}
	}
	return false
}

func isSecurityGroupAllowed(instanceSGs []string, allowedSGs []v1alpha1.SecurityGroup) bool {
	allowedIDs := make([]string, 0, len(allowedSGs))
	for _, sg := range allowedSGs {
		allowedIDs = append(allowedIDs, sg.ID)
	}
	return securitygroups.EqualIDs(instanceSGs, allowedIDs)
}

// calculateNodeClassHash calculates a hash of the ECSNodeClass configuration
// This hash is used for drift detection - when the NodeClass config changes,
// the hash will change, triggering node replacement
func calculateNodeClassHash(nodeClass *v1alpha1.ECSNodeClass) string {
	// NodeClassHashInput contains the fields that should trigger drift when changed
	type NodeClassHashInput struct {
		VSwitchSelectorTerms       []v1alpha1.VSwitchSelectorTerm       `json:"vSwitchSelectorTerms"`
		SecurityGroupSelectorTerms []v1alpha1.SecurityGroupSelectorTerm `json:"securityGroupSelectorTerms"`
		ImageSelectorTerms         []v1alpha1.ImageSelectorTerm         `json:"imageSelectorTerms"`
		ImageFamily                *string                              `json:"imageFamily,omitempty"`
		UserData                   *string                              `json:"userData,omitempty"`
		Kubelet                    *v1alpha1.KubeletConfiguration       `json:"kubelet,omitempty"`
		Tags                       map[string]string                    `json:"tags,omitempty"`
		Role                       *string                              `json:"role,omitempty"`
		MetadataOptions            *v1alpha1.MetadataOptions            `json:"metadataOptions,omitempty"`
		SystemDisk                 *v1alpha1.SystemDiskSpec             `json:"systemDisk,omitempty"`
		DataDisks                  []v1alpha1.DataDiskSpec              `json:"dataDisks,omitempty"`
		InstanceStorePolicy        *string                              `json:"instanceStorePolicy,omitempty"`
	}

	hashInput := NodeClassHashInput{
		VSwitchSelectorTerms:       nodeClass.Spec.VSwitchSelectorTerms,
		SecurityGroupSelectorTerms: nodeClass.Spec.SecurityGroupSelectorTerms,
		ImageSelectorTerms:         nodeClass.Spec.ImageSelectorTerms,
		UserData:                   nodeClass.Spec.UserData,
		Kubelet:                    nodeClass.Spec.Kubelet,
		Tags:                       nodeClass.Spec.Tags,
		Role:                       nodeClass.Spec.Role,
		MetadataOptions:            nodeClass.Spec.MetadataOptions,
		SystemDisk:                 nodeClass.Spec.SystemDisk,
		DataDisks:                  nodeClass.Spec.DataDisks,
		InstanceStorePolicy:        nodeClass.Spec.InstanceStorePolicy,
	}

	// Serialize to JSON with deterministic ordering
	jsonData, err := json.Marshal(hashInput)
	if err != nil {
		// This should never happen with valid structs
		// Return a fallback hash based on object generation
		return fmt.Sprintf("error-%d", nodeClass.Generation)
	}

	// Calculate SHA-256 hash
	hash := sha256.Sum256(jsonData)

	// Return first 16 characters (64 bits) as hex string
	return hex.EncodeToString(hash[:8])
}

// calculateOverhead calculates the overhead for a given instance type based on its capacity
// Following AWS Karpenter's approach with vmMemoryOverheadPercent
func calculateOverhead(ctx context.Context, instanceType *instancetype.InstanceType) corev1.ResourceList {
	// Get the options
	opts := options.FromContext(ctx)

	// Calculate memory overhead based on percentage
	memoryOverhead := resource.Quantity{}
	if instanceType.Memory != nil {
		// Calculate overhead as a percentage of total memory
		overheadBytes := int64(math.Ceil(float64(instanceType.Memory.Value()) * opts.VMMemoryOverheadPercent))
		memoryOverhead = *resource.NewQuantity(overheadBytes, resource.BinarySI)

		// Ensure we have at least the fixed overhead as minimum
		fixedOverhead, err := resource.ParseQuantity(opts.VMMemoryOverhead)
		if err != nil {
			// Log error and use a safe default
			log.FromContext(ctx).V(1).Info("Failed to parse VMMemoryOverhead, using default",
				"value", opts.VMMemoryOverhead,
				"error", err)
			fixedOverhead = resource.MustParse("100Mi")
		}
		if memoryOverhead.Cmp(fixedOverhead) < 0 {
			memoryOverhead = fixedOverhead
		}
	}

	// For CPU, we keep a fixed overhead similar to AWS approach
	cpuOverhead := resource.MustParse("100m")

	return corev1.ResourceList{
		corev1.ResourceCPU:    cpuOverhead,
		corev1.ResourceMemory: memoryOverhead,
	}
}

// subtractQuantity subtracts b from a, returning zero if result is negative
func subtractQuantity(a, b resource.Quantity) resource.Quantity {
	result := a.DeepCopy()
	result.Sub(b)
	if result.Sign() < 0 {
		return *resource.NewQuantity(0, result.Format)
	}
	return result
}

// divideQuantity divides quantity by divisor
func divideQuantity(q resource.Quantity, divisor int64) resource.Quantity {
	if divisor == 0 {
		return *resource.NewQuantity(0, q.Format)
	}
	value := q.Value() / divisor
	return *resource.NewQuantity(value, q.Format)
}

func resourcesSubtract(lhs, rhs corev1.ResourceList) corev1.ResourceList {
	result := make(corev1.ResourceList, len(lhs))
	for k, v := range lhs {
		result[k] = v.DeepCopy()
	}
	for resourceName := range lhs {
		current := lhs[resourceName]
		if rhsValue, ok := rhs[resourceName]; ok {
			current.Sub(rhsValue)
		}
		result[resourceName] = current
	}
	return result
}

// ephemeralStorageCapacity computes the node ephemeral-storage capacity from
// the normalized ECSNodeClass system disk size (defaulting to 40Gi when unset).
// DataDisks are intentionally excluded because ACK bootstrap does not mount
// them as kubelet/containerd nodefs; RAID0 instance store is also excluded until
// local disk RAID0 formatting/mounting is implemented in bootstrap.
func ephemeralStorageCapacity(nodeClass *v1alpha1.ECSNodeClass) (*resource.Quantity, error) {
	var spec v1alpha1.ECSNodeClassSpec
	if nodeClass != nil {
		spec = nodeClass.Spec
	}
	disks, err := v1alpha1.NormalizeDisks(spec)
	if err != nil {
		return nil, err
	}
	storageBytes := int64(disks.SystemDisk.Size) * 1024 * 1024 * 1024
	return resource.NewQuantity(storageBytes, resource.BinarySI), nil
}

// calculateInstanceTypeOverhead computes KubeReserved, SystemReserved, and
// EvictionThreshold for an instance type, incorporating ephemeral-storage
// defaults and optional ECSNodeClass kubelet configuration overrides.
func calculateInstanceTypeOverhead(ctx context.Context, it *instancetype.InstanceType, capacity corev1.ResourceList, nodeClass *v1alpha1.ECSNodeClass) *cloudprovider.InstanceTypeOverhead {
	baseOverhead := calculateOverhead(ctx, it)

	kubeReserved := corev1.ResourceList{
		corev1.ResourceCPU:              baseOverhead[corev1.ResourceCPU],
		corev1.ResourceEphemeralStorage: resource.MustParse(defaultKubeReservedEphemeralStorage),
	}
	systemReserved := corev1.ResourceList{
		corev1.ResourceMemory: baseOverhead[corev1.ResourceMemory],
	}
	evictionThreshold := corev1.ResourceList{}

	storageCap := capacity[corev1.ResourceEphemeralStorage]
	if storageCap.Sign() > 0 {
		defaultEvictionBytes := int64(math.Ceil(float64(storageCap.Value()) * defaultEvictionNodeFSAvailablePct / 100.0))
		evictionThreshold[corev1.ResourceEphemeralStorage] = *resource.NewQuantity(defaultEvictionBytes, resource.BinarySI)
	}

	if nodeClass != nil && nodeClass.Spec.Kubelet != nil {
		kc := nodeClass.Spec.Kubelet

		applyReservedOverrides(ctx, kubeReserved, kc.KubeReserved, "kubeReserved")

		// Apply systemReserved overrides while preserving VM memory overhead so
		// hypervisor memory reservation is not lost when users set systemReserved.memory.
		userSystemReserved := corev1.ResourceList{}
		applyReservedOverrides(ctx, userSystemReserved, kc.SystemReserved, "systemReserved")
		for name, q := range userSystemReserved {
			if name == corev1.ResourceMemory {
				mem := systemReserved[corev1.ResourceMemory]
				mem.Add(q)
				systemReserved[corev1.ResourceMemory] = mem
			} else {
				systemReserved[name] = q
			}
		}

		applyEvictionOverrides(ctx, evictionThreshold, capacity, kc.EvictionHard, kc.EvictionSoft)
	}

	clampEphemeralStorageOverhead(ctx, storageCap, evictionThreshold, kubeReserved, systemReserved)

	return &cloudprovider.InstanceTypeOverhead{
		KubeReserved:      kubeReserved,
		SystemReserved:    systemReserved,
		EvictionThreshold: evictionThreshold,
	}
}

func applyReservedOverrides(ctx context.Context, target corev1.ResourceList, overrides map[corev1.ResourceName]string, fieldName string) {
	for name, raw := range overrides {
		q, err := resource.ParseQuantity(raw)
		if err != nil || q.Sign() < 0 {
			log.FromContext(ctx).V(1).Info("Ignoring invalid kubelet reserved quantity",
				"field", fieldName, "resource", name, "value", raw, "error", err)
			continue
		}
		target[name] = q
	}
}

func applyEvictionOverrides(ctx context.Context, evictionThreshold corev1.ResourceList, capacity corev1.ResourceList, evictionHard, evictionSoft map[string]string) {
	override := corev1.ResourceList{}
	hasMemOverride := false
	hasStorageOverride := false

	for _, signals := range []map[string]string{evictionHard, evictionSoft} {
		if len(signals) == 0 {
			continue
		}
		if raw, ok := signals[evictionSignalMemoryAvailable]; ok {
			if q, valid := parseEvictionSignal(ctx, capacity[corev1.ResourceMemory], raw, evictionSignalMemoryAvailable); valid {
				if !hasMemOverride || q.Cmp(override[corev1.ResourceMemory]) > 0 {
					override[corev1.ResourceMemory] = q
					hasMemOverride = true
				}
			}
		}
		if raw, ok := signals[evictionSignalNodeFSAvailable]; ok {
			if q, valid := parseEvictionSignal(ctx, capacity[corev1.ResourceEphemeralStorage], raw, evictionSignalNodeFSAvailable); valid {
				if !hasStorageOverride || q.Cmp(override[corev1.ResourceEphemeralStorage]) > 0 {
					override[corev1.ResourceEphemeralStorage] = q
					hasStorageOverride = true
				}
			}
		}
	}

	if hasMemOverride {
		evictionThreshold[corev1.ResourceMemory] = override[corev1.ResourceMemory]
	}
	if hasStorageOverride {
		evictionThreshold[corev1.ResourceEphemeralStorage] = override[corev1.ResourceEphemeralStorage]
	}
}

func parseEvictionSignal(ctx context.Context, capacity resource.Quantity, raw, signal string) (resource.Quantity, bool) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasSuffix(trimmed, "%") {
		pct, err := strconv.ParseFloat(strings.TrimSuffix(trimmed, "%"), 64)
		if err != nil || math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 0 || pct > 100 {
			log.FromContext(ctx).V(1).Info("Ignoring invalid kubelet eviction percentage",
				"signal", signal, "value", raw, "error", err)
			return resource.Quantity{}, false
		}
		// Per kubelet configuration spec, 100% disables the eviction threshold.
		if pct == 100 {
			return *resource.NewQuantity(0, resource.BinarySI), true
		}
		bytes := int64(math.Ceil(float64(capacity.Value()) * pct / 100.0))
		return *resource.NewQuantity(bytes, resource.BinarySI), true
	}

	q, err := resource.ParseQuantity(trimmed)
	if err != nil || q.Sign() < 0 {
		log.FromContext(ctx).V(1).Info("Ignoring invalid kubelet eviction quantity",
			"signal", signal, "value", raw, "error", err)
		return resource.Quantity{}, false
	}
	return q, true
}

// clampEphemeralStorageOverhead caps the combined ephemeral-storage overhead to
// capacity so Allocatable[ephemeral-storage] never becomes negative (negative
// allocatable causes Karpenter core's resources.Fits to reject all pods).
func clampEphemeralStorageOverhead(ctx context.Context, capacity resource.Quantity, components ...corev1.ResourceList) {
	remaining := capacity.Value()
	if remaining < 0 {
		remaining = 0
	}
	clamped := false
	for _, list := range components {
		q, ok := list[corev1.ResourceEphemeralStorage]
		if !ok {
			continue
		}
		if q.Value() > remaining {
			list[corev1.ResourceEphemeralStorage] = *resource.NewQuantity(remaining, resource.BinarySI)
			remaining = 0
			clamped = true
		} else {
			remaining -= q.Value()
		}
	}
	if clamped {
		log.FromContext(ctx).Info("Clamped ephemeral-storage overhead to systemDisk capacity to prevent negative allocatable",
			"capacity", capacity.String())
	}
}

// calculateCapacityAndOverhead calculates capacity and structured overhead for an instance type.
func (c *CloudProvider) calculateCapacityAndOverhead(ctx context.Context, it *instancetype.InstanceType, nodeClass *v1alpha1.ECSNodeClass) (corev1.ResourceList, *cloudprovider.InstanceTypeOverhead, error) {
	if it.CPU == nil || it.Memory == nil {
		return nil, nil, fmt.Errorf("instance type %s has nil CPU or Memory", it.Name)
	}

	ephemeralStorage, err := ephemeralStorageCapacity(nodeClass)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to calculate ephemeral-storage capacity: %w", err)
	}

	// Create capacity ResourceList
	capacity := corev1.ResourceList{
		corev1.ResourceCPU:              *it.CPU,
		corev1.ResourceMemory:           *it.Memory,
		corev1.ResourcePods:             *resource.NewQuantity(DefaultPodsLimit, resource.DecimalSI),
		corev1.ResourceEphemeralStorage: *ephemeralStorage,
	}

	// Add GPU resources if available
	if it.GPU != nil {
		if it.GPU.Count != nil && it.GPU.Count.Value() > 0 {
			capacity[v1alpha1.ResourceGPU] = *it.GPU.Count
		}
		if it.GPU.Memory != nil && it.GPU.Memory.Value() > 0 {
			capacity[v1alpha1.ResourceGPUMemory] = *it.GPU.Memory
		}
	}

	// Optimize ResourcePods based on network config
	if c.clusterNetworkConfig != nil {
		if c.clusterNetworkConfig.ClusterNetwork == "terway-eniip" {
			capacity[corev1.ResourcePods] = *resource.NewQuantity(int64((it.EniQuantity-1)*it.EniPrivateIpAddressQuantity+3), resource.DecimalSI)
			capacity[ResourcePodsForExclusiveEniEnabled] = *resource.NewQuantity(int64(it.EniQuantity)-1+3, resource.DecimalSI)
		} else if c.clusterNetworkConfig.ClusterNetwork == "kube-flannel-ds" || c.clusterNetworkConfig.ClusterNetwork == "kube-flannel-ds-vxlan" {
			if c.clusterNetworkConfig.MaxPods > 0 {
				capacity[corev1.ResourcePods] = *resource.NewQuantity(c.clusterNetworkConfig.MaxPods, resource.DecimalSI)
			}
		}
	}

	overhead := calculateInstanceTypeOverhead(ctx, it, capacity, nodeClass)
	return capacity, overhead, nil
}

// calculateCapacityAndAllocatable calculates capacity and allocatable resources for an instance type
func (c *CloudProvider) calculateCapacityAndAllocatable(ctx context.Context, it *instancetype.InstanceType, nodeClass *v1alpha1.ECSNodeClass) (capacity, allocatable corev1.ResourceList, err error) {
	capacity, overhead, err := c.calculateCapacityAndOverhead(ctx, it, nodeClass)
	if err != nil {
		return nil, nil, err
	}
	allocatable = karpenterresources.Subtract(capacity, overhead.Total())
	return capacity, allocatable, nil
}

// parseLaunchTime parses instance creation time with fallback to current time
func parseLaunchTime(ctx context.Context, instanceID, creationTime string) time.Time {
	launchTime, err := time.Parse(time.RFC3339, creationTime)
	if err != nil {
		// Log warning and use current time as fallback
		log.FromContext(ctx).V(1).Info("Failed to parse instance creation time, using current time",
			"instanceID", instanceID,
			"creationTime", creationTime,
			"error", err)
		return time.Now()
	}
	return launchTime
}
