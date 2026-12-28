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

package v1alpha1

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

var ramRoleNameRegex = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
var imageOwnerIDRegex = regexp.MustCompile(`^[1-9][0-9]{5,19}$`)
var imageIDRegex = regexp.MustCompile(`^(?:m-[A-Za-z0-9._:-]{1,126}|[A-Za-z0-9][A-Za-z0-9._:-]{0,126}\.(?:vhd|qcow2))$`)

// Validate validates the ECSNodeClass spec
func (nc *ECSNodeClass) Validate() error {
	if err := nc.validateTags(); err != nil {
		return err
	}
	if err := nc.validateLaunchTemplate(); err != nil {
		return err
	}
	if nc.Spec.LaunchTemplateID != nil {
		return nil
	}
	if err := nc.validateVSwitchSelectors(); err != nil {
		return err
	}
	if err := nc.validateSecurityGroupSelectors(); err != nil {
		return err
	}
	if err := nc.validateImageSelectors(); err != nil {
		return err
	}
	if err := nc.validateRole(); err != nil {
		return err
	}
	if err := nc.validateSystemDisk(); err != nil {
		return err
	}
	if err := nc.validateDataDisks(); err != nil {
		return err
	}
	if _, err := NormalizeDisks(nc.Spec); err != nil {
		return err
	}
	if err := nc.validateSpotConfig(); err != nil {
		return err
	}
	if err := nc.validateCapacityReservation(); err != nil {
		return err
	}
	if err := nc.validateMetadataOptions(); err != nil {
		return err
	}
	if err := nc.validateKubelet(); err != nil {
		return err
	}
	return nil
}

func (nc *ECSNodeClass) validateLaunchTemplate() error {
	if nc.Spec.LaunchTemplateVersion != nil && nc.Spec.LaunchTemplateID == nil {
		return fmt.Errorf("launchTemplateVersion requires launchTemplateID")
	}
	if nc.Spec.LaunchTemplateVersion != nil && *nc.Spec.LaunchTemplateVersion <= 0 {
		return fmt.Errorf("launchTemplateVersion must be greater than 0")
	}
	if nc.Spec.LaunchTemplateID == nil {
		return nil
	}
	if !isValidResourceID(*nc.Spec.LaunchTemplateID, "lt") {
		return fmt.Errorf("launchTemplateID is not a valid launch template ID")
	}
	if len(nc.Spec.VSwitchSelectorTerms) > 0 ||
		len(nc.Spec.SecurityGroupSelectorTerms) > 0 ||
		len(nc.Spec.ImageSelectorTerms) > 0 ||
		nc.Spec.SystemDisk != nil ||
		len(nc.Spec.DataDisks) > 0 ||
		nc.Spec.UserData != nil ||
		nc.Spec.SpotStrategy != nil ||
		nc.Spec.SpotPriceLimit != nil {
		return fmt.Errorf("launchTemplateID cannot be combined with selectors, disk configuration, userData, or spot configuration")
	}
	return nil
}

func (nc *ECSNodeClass) validateTags() error {
	restricted := map[string]bool{
		TagManagedBy:            true,
		TagClusterID:            true,
		TagNodePool:             true,
		TagNodeClaim:            true,
		TagKubeletMaxPods:       true,
		"kubernetes.io/cluster": true,
	}
	for key := range nc.Spec.Tags {
		if restricted[key] {
			return fmt.Errorf("tags contains restricted key %q", key)
		}
	}
	return nil
}

func (nc *ECSNodeClass) validateRole() error {
	if nc.Spec.Role == nil {
		return nil
	}
	role := *nc.Spec.Role
	if role != strings.TrimSpace(role) {
		return fmt.Errorf("role must not contain leading or trailing whitespace")
	}
	if len(role) < 1 || len(role) > 64 {
		return fmt.Errorf("role must be between 1 and 64 characters")
	}
	if strings.HasPrefix(role, "acs:ram::") && strings.Contains(role, ":role/") {
		return fmt.Errorf("role must be a RAM role name, not an ARN")
	}
	if !ramRoleNameRegex.MatchString(role) {
		return fmt.Errorf("role must match ^[A-Za-z0-9._-]{1,64}$")
	}
	return nil
}

func (nc *ECSNodeClass) validateVSwitchSelectors() error {
	if len(nc.Spec.VSwitchSelectorTerms) == 0 {
		return fmt.Errorf("vSwitchSelectorTerms is required")
	}
	if len(nc.Spec.VSwitchSelectorTerms) > 30 {
		return fmt.Errorf("vSwitchSelectorTerms may contain at most 30 terms, got %d", len(nc.Spec.VSwitchSelectorTerms))
	}
	for i, term := range nc.Spec.VSwitchSelectorTerms {
		if term.ID == nil && len(term.Tags) == 0 && term.ZoneID == nil {
			return fmt.Errorf("vSwitchSelectorTerms[%d] must specify at least one of: id, tags, or zoneID", i)
		}
		if term.ID != nil && (len(term.Tags) > 0 || term.ZoneID != nil) {
			return fmt.Errorf("vSwitchSelectorTerms[%d].id is mutually exclusive with tags and zoneID", i)
		}
		if err := validateSelectorTags(fmt.Sprintf("vSwitchSelectorTerms[%d].tags", i), term.Tags, true); err != nil {
			return err
		}
		if term.ID != nil && !isValidResourceID(*term.ID, "vsw") {
			return fmt.Errorf("vSwitchSelectorTerms[%d].id is not a valid VSwitch ID", i)
		}
	}
	return nil
}

func (nc *ECSNodeClass) validateSecurityGroupSelectors() error {
	if len(nc.Spec.SecurityGroupSelectorTerms) == 0 {
		return fmt.Errorf("securityGroupSelectorTerms is required")
	}
	if len(nc.Spec.SecurityGroupSelectorTerms) > 30 {
		return fmt.Errorf("securityGroupSelectorTerms may contain at most 30 terms, got %d", len(nc.Spec.SecurityGroupSelectorTerms))
	}
	for i, term := range nc.Spec.SecurityGroupSelectorTerms {
		if term.ID == nil && term.Name == nil && len(term.Tags) == 0 {
			return fmt.Errorf("securityGroupSelectorTerms[%d] must specify at least one of: id, name, or tags", i)
		}
		if term.ID != nil && (term.Name != nil || len(term.Tags) > 0) {
			return fmt.Errorf("securityGroupSelectorTerms[%d].id is mutually exclusive with name and tags", i)
		}
		if term.Name != nil && (term.ID != nil || len(term.Tags) > 0) {
			return fmt.Errorf("securityGroupSelectorTerms[%d].name is mutually exclusive with id and tags", i)
		}
		if err := validateSelectorTags(fmt.Sprintf("securityGroupSelectorTerms[%d].tags", i), term.Tags, false); err != nil {
			return err
		}
		if term.ID != nil && !isValidResourceID(*term.ID, "sg") {
			return fmt.Errorf("securityGroupSelectorTerms[%d].id is not a valid security group ID", i)
		}
	}
	return nil
}

func (nc *ECSNodeClass) validateImageSelectors() error {
	if len(nc.Spec.ImageSelectorTerms) == 0 {
		return fmt.Errorf("imageSelectorTerms is required")
	}
	if len(nc.Spec.ImageSelectorTerms) > 30 {
		return fmt.Errorf("imageSelectorTerms may contain at most 30 terms, got %d", len(nc.Spec.ImageSelectorTerms))
	}
	for i, term := range nc.Spec.ImageSelectorTerms {
		count := 0
		if term.ID != nil {
			count++
		}
		if term.ImageFamily != nil {
			count++
		}
		if term.ImageOwnerAlias != nil {
			count++
		}
		if term.Name != nil {
			count++
		}
		if term.ImageFamily != nil {
			count++
		}
		if len(term.Tags) > 0 {
			count++
		}
		if count == 0 {
			if term.ImageOwnerID != nil {
				return fmt.Errorf("imageSelectorTerms[%d].imageOwnerID cannot be the only selector", i)
			}
			return fmt.Errorf("imageSelectorTerms[%d] must specify at least one of: id, imageFamily, imageOwnerAlias, name, or tags", i)
		}
		if term.ID != nil && (term.ImageFamily != nil || term.ImageOwnerAlias != nil || term.Name != nil || term.ImageOwnerID != nil || len(term.Tags) > 0) {
			return fmt.Errorf("imageSelectorTerms[%d].id is mutually exclusive with imageFamily, imageOwnerAlias, imageOwnerID, name, and tags", i)
		}
		if err := validateSelectorTags(fmt.Sprintf("imageSelectorTerms[%d].tags", i), term.Tags, true); err != nil {
			return err
		}
		if term.ID != nil && !imageIDRegex.MatchString(*term.ID) {
			return fmt.Errorf("imageSelectorTerms[%d].id is not a valid image ID", i)
		}
		if term.ImageOwnerAlias != nil && !isValidImageOwnerAlias(*term.ImageOwnerAlias) {
			return fmt.Errorf("imageSelectorTerms[%d].imageOwnerAlias must be one of: system, self, others, marketplace", i)
		}
		if term.ImageOwnerID != nil && !imageOwnerIDRegex.MatchString(*term.ImageOwnerID) {
			return fmt.Errorf("imageSelectorTerms[%d].imageOwnerID must match ^[1-9][0-9]{5,19}$", i)
		}
	}
	return nil
}

func validateSelectorTags(field string, tags map[string]string, limit bool) error {
	if len(tags) == 0 {
		return nil
	}
	if limit && len(tags) > 20 {
		return fmt.Errorf("%s may contain at most 20 entries, got %d", field, len(tags))
	}
	for key, value := range tags {
		if key == "" {
			return fmt.Errorf("%s key must be non-empty", field)
		}
		if value == "" {
			return fmt.Errorf("%s[%q] value must be non-empty", field, key)
		}
	}
	return nil
}

func (nc *ECSNodeClass) validateSystemDisk() error {
	if nc.Spec.SystemDisk == nil {
		return nil
	}
	disk := nc.Spec.SystemDisk
	size := defaultSystemDiskSize
	if disk.Size != nil {
		size = *disk.Size
	}
	if err := validateDiskCategoryAndSize("systemDisk", disk.Category, size); err != nil {
		return err
	}
	if disk.PerformanceLevel != nil && !isValidPerformanceLevel(*disk.PerformanceLevel) {
		return fmt.Errorf("systemDisk.performanceLevel must be one of: PL0, PL1, PL2, PL3")
	}
	return nil
}

func (nc *ECSNodeClass) validateDataDisks() error {
	if len(nc.Spec.DataDisks) > 16 {
		return fmt.Errorf("maximum 16 data disks allowed, got %d", len(nc.Spec.DataDisks))
	}
	for i, disk := range nc.Spec.DataDisks {
		if err := validateDiskCategoryAndSize(fmt.Sprintf("dataDisks[%d]", i), disk.Category, disk.Size); err != nil {
			return err
		}
		if disk.PerformanceLevel != nil && !isValidPerformanceLevel(*disk.PerformanceLevel) {
			return fmt.Errorf("dataDisks[%d].performanceLevel must be one of: PL0, PL1, PL2, PL3", i)
		}
	}
	return nil
}

func (nc *ECSNodeClass) validateSpotConfig() error {
	if nc.Spec.SpotStrategy != nil {
		if !isValidSpotStrategy(*nc.Spec.SpotStrategy) {
			return fmt.Errorf("spotStrategy must be one of: SpotAsPriceGo, SpotWithPriceLimit")
		}
		if *nc.Spec.SpotStrategy == "SpotWithPriceLimit" && nc.Spec.SpotPriceLimit == nil {
			return fmt.Errorf("spotPriceLimit is required when spotStrategy is SpotWithPriceLimit")
		}
	}
	if nc.Spec.SpotPriceLimit != nil && *nc.Spec.SpotPriceLimit <= 0 {
		return fmt.Errorf("spotPriceLimit must be greater than 0")
	}
	return nil
}

func (nc *ECSNodeClass) validateCapacityReservation() error {
	if nc.Spec.CapacityReservationPreference != nil {
		if !isValidCapacityReservationPreference(*nc.Spec.CapacityReservationPreference) {
			return fmt.Errorf("capacityReservationPreference must be one of: open, target, none")
		}
	}
	// Validate capacity reservation selector terms
	for i, term := range nc.Spec.CapacityReservationSelectorTerms {
		if term.ID == nil && len(term.Tags) == 0 {
			return fmt.Errorf("capacityReservationSelectorTerms[%d] must specify at least one of: id or tags", i)
		}
		if term.ID != nil && len(term.Tags) > 0 {
			return fmt.Errorf("capacityReservationSelectorTerms[%d].id cannot be combined with tags", i)
		}
		if term.ID != nil && !isValidResourceID(*term.ID, "crp") {
			return fmt.Errorf("capacityReservationSelectorTerms[%d].id is not a valid capacity reservation ID", i)
		}
	}
	return nil
}

// Helper functions

func isValidResourceID(id, prefix string) bool {
	pattern := fmt.Sprintf("^%s-[a-z0-9]+$", prefix)
	matched, _ := regexp.MatchString(pattern, id)
	return matched
}

func isValidImageOwnerAlias(owner string) bool {
	return owner == "system" || owner == "self" || owner == "others" || owner == "marketplace"
}

func isValidPerformanceLevel(level string) bool {
	validLevels := map[string]bool{
		"PL0": true,
		"PL1": true,
		"PL2": true,
		"PL3": true,
	}
	return validLevels[level]
}

func isValidSpotStrategy(strategy string) bool {
	return strategy == "SpotAsPriceGo" || strategy == "SpotWithPriceLimit"
}

func isValidCapacityReservationPreference(pref string) bool {
	return pref == "open" || pref == "none" || pref == "target"
}

func (nc *ECSNodeClass) validateKubelet() error {
	if nc.Spec.Kubelet == nil {
		return nil
	}
	kubelet := nc.Spec.Kubelet
	if kubelet.ImageGCHighThresholdPercent != nil {
		if *kubelet.ImageGCHighThresholdPercent < 0 || *kubelet.ImageGCHighThresholdPercent > 100 {
			return fmt.Errorf("kubelet.imageGCHighThresholdPercent must be between 0 and 100")
		}
	}
	if kubelet.ImageGCLowThresholdPercent != nil {
		if *kubelet.ImageGCLowThresholdPercent < 0 || *kubelet.ImageGCLowThresholdPercent > 100 {
			return fmt.Errorf("kubelet.imageGCLowThresholdPercent must be between 0 and 100")
		}
	}
	if kubelet.ImageGCHighThresholdPercent != nil && kubelet.ImageGCLowThresholdPercent != nil &&
		*kubelet.ImageGCHighThresholdPercent < *kubelet.ImageGCLowThresholdPercent {
		return fmt.Errorf("kubelet.imageGCHighThresholdPercent must be greater than or equal to imageGCLowThresholdPercent")
	}
	if err := validateKubeletReserved("kubelet.kubeReserved", kubelet.KubeReserved); err != nil {
		return err
	}
	if err := validateKubeletReserved("kubelet.systemReserved", kubelet.SystemReserved); err != nil {
		return err
	}
	if err := validateKubeletEvictionThresholds("kubelet.evictionHard", kubelet.EvictionHard); err != nil {
		return err
	}
	if err := validateKubeletEvictionThresholds("kubelet.evictionSoft", kubelet.EvictionSoft); err != nil {
		return err
	}
	return nil
}

func validateKubeletReserved(field string, values map[corev1.ResourceName]string) error {
	for name, raw := range values {
		q, err := resource.ParseQuantity(strings.TrimSpace(raw))
		if err != nil {
			return fmt.Errorf("%s[%q] has invalid quantity %q: %w", field, name, raw, err)
		}
		if q.Sign() < 0 {
			return fmt.Errorf("%s[%q] must be non-negative, got %q", field, name, raw)
		}
	}
	return nil
}

func validateKubeletEvictionThresholds(field string, thresholds map[string]string) error {
	for key, raw := range thresholds {
		trimmed := strings.TrimSpace(raw)
		if strings.HasSuffix(trimmed, "%") {
			pct, err := strconv.ParseFloat(strings.TrimSuffix(trimmed, "%"), 64)
			if err != nil || math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 0 || pct > 100 {
				return fmt.Errorf("%s[%q] percentage must be between 0%% and 100%%, got %q", field, key, raw)
			}
			continue
		}
		q, err := resource.ParseQuantity(trimmed)
		if err != nil {
			return fmt.Errorf("%s[%q] has invalid threshold %q: %w", field, key, raw, err)
		}
		if q.Sign() < 0 {
			return fmt.Errorf("%s[%q] must be non-negative, got %q", field, key, raw)
		}
	}
	return nil
}

func (nc *ECSNodeClass) validateMetadataOptions() error {
	if nc.Spec.MetadataOptions == nil {
		return nil
	}
	validTokens := map[string]bool{"optional": true, "required": true}
	if !validTokens[nc.Spec.MetadataOptions.HttpTokens] {
		return fmt.Errorf("metadataOptions.httpTokens must be one of: optional, required")
	}
	if nc.Spec.MetadataOptions.HttpEndpoint != nil {
		validEndpoints := map[string]bool{"enabled": true, "disabled": true}
		if !validEndpoints[*nc.Spec.MetadataOptions.HttpEndpoint] {
			return fmt.Errorf("metadataOptions.httpEndpoint must be one of: enabled, disabled")
		}
	}
	if nc.Spec.MetadataOptions.HttpPutResponseHopLimit != nil {
		if *nc.Spec.MetadataOptions.HttpPutResponseHopLimit < 1 || *nc.Spec.MetadataOptions.HttpPutResponseHopLimit > 64 {
			return fmt.Errorf("metadataOptions.httpPutResponseHopLimit must be between 1 and 64")
		}
	}
	return nil
}
