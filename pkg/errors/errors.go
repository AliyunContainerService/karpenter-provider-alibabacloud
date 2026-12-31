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

package errors

import (
	"context"
	stderrors "errors"
	"fmt"
	"net"
	"strings"
	"syscall"

	"github.com/alibabacloud-go/tea/tea"
)

// Error codes from Alibaba Cloud ECS API
const (
	// Resource shortage errors (Retryable with fallback)
	ErrCodeNoStock                      = "OperationDenied.NoStock"
	ErrCodeZoneNotOnSale                = "Zone.NotOnSale"
	ErrCodeZoneNotOnSaleForCapacityType = "Zone.NotOnSaleForCapacityType"
	ErrCodeZoneCapacityTypeNotOnSale    = "OperationDenied.ZoneCapacityTypeNotOnSale"
	ErrCodeInsufficientBalance          = "InsufficientBalance"
	ErrCodeVSwitchIPNotEnough           = "InvalidVSwitchId.IpNotEnough"
	ErrCodeVSwitchIPNotEnoughShort      = "VSwitchIpNotEnough"
	ErrCodeVSwitchIPNotEnoughWithEip    = "InvalidVSwitchId.IpNotEnoughWithEip"
	ErrCodeEniPrivateIPNotEnough        = "EniPrivateIpAddressNotEnough"
	// ErrCodeResourceTypeNotSupported is returned when the requested instance type
	// is not sellable in the target zone (e.g. an arm64 family that only exists in
	// some zones of the region). This is zone-specific: the same instance type may
	// be available in another zone, so it must trigger the vSwitch/zone fallback
	// rather than failing the whole launch.
	ErrCodeResourceTypeNotSupported     = "InvalidResourceType.NotSupported"
	ErrCodeResourceNotAvailable         = "ResourceNotAvailable"
	ErrCodeResourceNotAvailableType     = "ResourceNotAvailable.InstanceType"
	ErrCodeInsufficientResourceCapacity = "InsufficientResourceCapacity"

	// Offering configuration incompatibility errors (e.g. NodeClass systemDisk.category
	// is unsupported by a specific instance type in a broad NodePool). Retryable across
	// other candidates without poisoning the cross-NodeClass global unavailable cache.
	ErrCodeInvalidSystemDiskCategory     = "InvalidSystemDiskCategory.ValueNotSupported"
	ErrCodeInstanceTypeNotSupportDiskCat = "InvalidInstanceType.NotSupportDiskCategory"

	// Spot capacity errors
	ErrCodeSpotStockNotEnough         = "OperationDenied.SpotStockNotEnough"
	ErrCodeSpotStockNotEnoughShort    = "SpotStockNotEnough"
	ErrCodeSpotNotEnough              = "Spot.NotEnough"
	ErrCodeSpotResourceNotAvailable   = "SpotResourceNotAvailable"
	ErrCodeSpotNotAvailable           = "OperationDenied.SpotNotAvailable"
	ErrCodeSpotUnavailable            = "OperationDenied.SpotUnavailable"
	ErrCodeSpotUnavailableShort       = "SpotUnavailable"
	ErrCodeSpotNotAvailableForAccount = "SpotNotAvailableForAccount"
	ErrCodeSpotPriceLimitTooLow       = "SpotPriceLimitTooLow"

	// Quota errors (Not retryable across same capacity type)
	ErrCodeQuotaExceedInstance = "QuotaExceed.Instance"
	ErrCodeQuotaExceedSpot     = "QuotaExceed.Spot"
	ErrCodeQuotaExceedElastic  = "QuotaExceeded.ElasticQuota"

	// Throttling / transient errors (Retryable with exponential backoff)
	ErrCodeThrottling         = "Throttling"
	ErrCodeThrottlingUser     = "Throttling.User"
	ErrCodeServiceUnavailable = "ServiceUnavailable"
	ErrCodeInternalError      = "InternalError"
	ErrCodeRequestTimeout     = "RequestTimeout"

	// Parameter errors (Not retryable)
	ErrCodeInvalidParameter       = "InvalidParameter"
	ErrCodeInvalidInstanceType    = "InvalidInstanceType.NotSupported"
	ErrCodeInvalidImageNotFound   = "InvalidImage.NotFound"
	ErrCodeInvalidVSwitchNotFound = "InvalidVSwitchId.NotFound"
	ErrCodeInvalidSGNotFound      = "InvalidSecurityGroupId.NotFound"

	// Permission errors (Not retryable)
	ErrCodeForbiddenRAM           = "Forbidden.RAM"
	ErrCodeForbiddenRiskControl   = "Forbidden.RiskControl"
	ErrCodeAccountStatusNotEnough = "InvalidAccountStatus.NotEnoughBalance"

	// Instance state errors
	ErrCodeIncorrectInstanceStatus = "IncorrectInstanceStatus"
	ErrCodeInstanceNotFound        = "InvalidInstanceId.NotFound"
	ErrCodeDeletionProtection      = "OperationDenied.DeletionProtection"
)

// CreateFailureClass categorizes ECS RunInstances errors to drive caching,
// candidate fallback, and Karpenter InsufficientCapacityError propagation.
type CreateFailureClass string

const (
	// FailureClassOfferingUnavailable indicates a specific (instanceType, zone, capacityType)
	// offering has no capacity or is unsupported in that zone.
	FailureClassOfferingUnavailable CreateFailureClass = "offering_unavailable"
	// FailureClassOfferingIncompatible indicates the offering does not support a NodeClass
	// attribute (such as systemDisk.category). Allows falling back to other candidates within
	// the same launch without poisoning the global cross-NodeClass unavailable cache, and does
	// NOT classify as InsufficientCapacityError if all candidates are incompatible.
	FailureClassOfferingIncompatible CreateFailureClass = "offering_incompatible"
	// FailureClassVSwitchIPExhausted indicates a specific vSwitch has run out of private IPs.
	FailureClassVSwitchIPExhausted CreateFailureClass = "vswitch_ip_exhausted"
	// FailureClassZoneCapacityUnavailable indicates an entire (zone, capacityType) is unavailable.
	FailureClassZoneCapacityUnavailable CreateFailureClass = "zone_capacity_unavailable"
	// FailureClassCapacityTypeUnavailable indicates an entire capacityType (e.g. spot) is
	// unavailable for the region or account, allowing fallback to another allowed capacityType.
	FailureClassCapacityTypeUnavailable CreateFailureClass = "capacity_type_unavailable"
	// FailureClassTransient indicates throttling, 5xx, timeout, or context cancellation.
	// Must NOT poison the unavailable cache and must NOT be reported as InsufficientCapacityError.
	FailureClassTransient CreateFailureClass = "transient"
	// FailureClassTerminal indicates invalid parameters, permissions, balance, or global quota.
	// Must fail fast without trying further candidates.
	FailureClassTerminal CreateFailureClass = "terminal"
)

// IsCapacityFailure returns true when the failure class represents capacity/stock/IP exhaustion
// that should be cached and allow falling back to other candidates.
func (c CreateFailureClass) IsCapacityFailure() bool {
	switch c {
	case FailureClassOfferingUnavailable,
		FailureClassVSwitchIPExhausted,
		FailureClassZoneCapacityUnavailable,
		FailureClassCapacityTypeUnavailable:
		return true
	default:
		return false
	}
}

// ClassifyCreateError classifies an ECS RunInstances error for caching and fallback decisions.
func ClassifyCreateError(err error) CreateFailureClass {
	if err == nil {
		return FailureClassTerminal
	}
	if stderrors.Is(err, context.DeadlineExceeded) || stderrors.Is(err, context.Canceled) {
		return FailureClassTransient
	}
	var netErr net.Error
	if stderrors.As(err, &netErr) && netErr.Timeout() {
		return FailureClassTransient
	}
	if stderrors.Is(err, syscall.ECONNRESET) {
		return FailureClassTransient
	}

	var sdkErr *tea.SDKError
	if stderrors.As(err, &sdkErr) {
		if sdkErr.StatusCode != nil && *sdkErr.StatusCode >= 500 {
			return FailureClassTransient
		}
		if sdkErr.Code != nil && *sdkErr.Code != "" {
			if class, ok := classifyECSCode(*sdkErr.Code); ok {
				return class
			}
		}
	}

	if class, ok := classifyErrorString(err.Error()); ok {
		return class
	}
	return FailureClassTerminal
}

func classifyECSCode(code string) (CreateFailureClass, bool) {
	switch code {
	case ErrCodeNoStock,
		ErrCodeSpotStockNotEnough,
		ErrCodeSpotStockNotEnoughShort,
		ErrCodeSpotNotEnough,
		ErrCodeSpotResourceNotAvailable,
		ErrCodeResourceTypeNotSupported,
		ErrCodeResourceNotAvailable,
		ErrCodeResourceNotAvailableType,
		ErrCodeInsufficientResourceCapacity:
		return FailureClassOfferingUnavailable, true

	case ErrCodeInvalidSystemDiskCategory,
		ErrCodeInstanceTypeNotSupportDiskCat:
		return FailureClassOfferingIncompatible, true

	case ErrCodeVSwitchIPNotEnough,
		ErrCodeVSwitchIPNotEnoughShort,
		ErrCodeVSwitchIPNotEnoughWithEip,
		ErrCodeEniPrivateIPNotEnough:
		return FailureClassVSwitchIPExhausted, true

	case ErrCodeZoneNotOnSale,
		ErrCodeZoneNotOnSaleForCapacityType,
		ErrCodeZoneCapacityTypeNotOnSale:
		return FailureClassZoneCapacityUnavailable, true

	case ErrCodeSpotNotAvailable,
		ErrCodeSpotUnavailable,
		ErrCodeSpotUnavailableShort,
		ErrCodeSpotNotAvailableForAccount,
		ErrCodeQuotaExceedSpot:
		return FailureClassCapacityTypeUnavailable, true

	case ErrCodeThrottling,
		ErrCodeThrottlingUser,
		ErrCodeServiceUnavailable,
		ErrCodeInternalError,
		ErrCodeRequestTimeout:
		return FailureClassTransient, true

	case ErrCodeInvalidParameter,
		ErrCodeInvalidInstanceType,
		ErrCodeInvalidImageNotFound,
		ErrCodeInvalidVSwitchNotFound,
		ErrCodeInvalidSGNotFound,
		ErrCodeForbiddenRAM,
		ErrCodeForbiddenRiskControl,
		ErrCodeAccountStatusNotEnough,
		ErrCodeInsufficientBalance,
		ErrCodeQuotaExceedInstance,
		ErrCodeQuotaExceedElastic,
		ErrCodeSpotPriceLimitTooLow:
		return FailureClassTerminal, true
	}
	if strings.HasPrefix(code, ErrCodeInvalidParameter+".") {
		return FailureClassTerminal, true
	}
	if strings.HasPrefix(code, ErrCodeRequestTimeout+".") {
		return FailureClassTransient, true
	}
	return "", false
}

func classifyErrorString(errMsg string) (CreateFailureClass, bool) {
	switch {
	case containsAny(errMsg,
		ErrCodeInvalidSystemDiskCategory,
		ErrCodeInstanceTypeNotSupportDiskCat):
		return FailureClassOfferingIncompatible, true

	case containsAny(errMsg,
		ErrCodeVSwitchIPNotEnough,
		ErrCodeVSwitchIPNotEnoughWithEip,
		ErrCodeVSwitchIPNotEnoughShort,
		ErrCodeEniPrivateIPNotEnough):
		return FailureClassVSwitchIPExhausted, true

	case containsAny(errMsg,
		ErrCodeZoneCapacityTypeNotOnSale,
		ErrCodeZoneNotOnSaleForCapacityType,
		ErrCodeZoneNotOnSale):
		return FailureClassZoneCapacityUnavailable, true

	case containsAny(errMsg,
		ErrCodeSpotNotAvailableForAccount,
		ErrCodeSpotNotAvailable,
		ErrCodeSpotUnavailable,
		ErrCodeSpotUnavailableShort,
		ErrCodeQuotaExceedSpot):
		return FailureClassCapacityTypeUnavailable, true

	case containsAny(errMsg,
		ErrCodeNoStock,
		ErrCodeSpotStockNotEnough,
		ErrCodeSpotStockNotEnoughShort,
		ErrCodeSpotNotEnough,
		ErrCodeSpotResourceNotAvailable,
		ErrCodeResourceTypeNotSupported,
		ErrCodeResourceNotAvailableType,
		ErrCodeResourceNotAvailable,
		ErrCodeInsufficientResourceCapacity):
		return FailureClassOfferingUnavailable, true

	case containsAny(errMsg,
		ErrCodeThrottlingUser,
		ErrCodeThrottling,
		ErrCodeServiceUnavailable,
		ErrCodeInternalError,
		ErrCodeRequestTimeout):
		return FailureClassTransient, true

	case containsAny(errMsg,
		ErrCodeInvalidParameter,
		ErrCodeInvalidInstanceType,
		ErrCodeInvalidImageNotFound,
		ErrCodeInvalidVSwitchNotFound,
		ErrCodeInvalidSGNotFound,
		ErrCodeForbiddenRAM,
		ErrCodeForbiddenRiskControl,
		ErrCodeAccountStatusNotEnough,
		ErrCodeInsufficientBalance,
		ErrCodeQuotaExceedInstance,
		ErrCodeQuotaExceedElastic,
		ErrCodeSpotPriceLimitTooLow):
		return FailureClassTerminal, true
	}
	return "", false
}

func containsAny(s string, substrings ...string) bool {
	for _, sub := range substrings {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// IsInsufficientCapacityError checks if the error is due to insufficient capacity
func IsInsufficientCapacityError(err error) bool {
	if err == nil {
		return false
	}
	return ClassifyCreateError(err).IsCapacityFailure()
}

// IsThrottlingError checks if the error is due to API throttling
func IsThrottlingError(err error) bool {
	if err == nil {
		return false
	}
	var sdkErr *tea.SDKError
	if stderrors.As(err, &sdkErr) && sdkErr.Code != nil {
		if *sdkErr.Code == ErrCodeThrottling || *sdkErr.Code == ErrCodeThrottlingUser {
			return true
		}
	}
	errMsg := err.Error()
	return strings.Contains(errMsg, ErrCodeThrottling) ||
		strings.Contains(errMsg, ErrCodeThrottlingUser)
}

// IsQuotaError checks if the error is due to quota limits
func IsQuotaError(err error) bool {
	if err == nil {
		return false
	}
	errMsg := err.Error()
	return strings.Contains(errMsg, ErrCodeQuotaExceedInstance) ||
		strings.Contains(errMsg, ErrCodeQuotaExceedSpot)
}

// IsParameterError checks if the error is due to invalid parameters
func IsParameterError(err error) bool {
	if err == nil {
		return false
	}
	errMsg := err.Error()
	return strings.Contains(errMsg, ErrCodeInvalidParameter) ||
		strings.Contains(errMsg, ErrCodeInvalidInstanceType)
}

// IsPermissionError checks if the error is due to permission issues
func IsPermissionError(err error) bool {
	if err == nil {
		return false
	}
	var sdkErr *tea.SDKError
	if stderrors.As(err, &sdkErr) && sdkErr.Code != nil {
		if *sdkErr.Code == ErrCodeForbiddenRAM || *sdkErr.Code == ErrCodeForbiddenRiskControl {
			return true
		}
	}
	errMsg := err.Error()
	return strings.Contains(errMsg, ErrCodeForbiddenRAM) ||
		strings.Contains(errMsg, ErrCodeForbiddenRiskControl)
}

// IsRetryable checks if the error is retryable
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	// Retryable: insufficient capacity, throttling
	// Not retryable: quota, parameter, permission errors
	return IsInsufficientCapacityError(err) || IsThrottlingError(err)
}

// NewInsufficientCapacityError creates a new insufficient capacity error
func NewInsufficientCapacityError(instanceType, zone string) error {
	return fmt.Errorf("insufficient capacity for instance type %s in zone %s", instanceType, zone)
}

// NewNotFoundError creates a new not found error
func NewNotFoundError(resourceType, identifier string) error {
	return fmt.Errorf("%s not found: %s", resourceType, identifier)
}

// IsNotFound checks if error is a not found error
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	errMsg := err.Error()
	return strings.Contains(errMsg, ErrCodeInstanceNotFound) ||
		strings.Contains(errMsg, ErrCodeInvalidImageNotFound) ||
		strings.Contains(errMsg, ErrCodeInvalidVSwitchNotFound) ||
		strings.Contains(errMsg, ErrCodeInvalidSGNotFound) ||
		strings.Contains(errMsg, "not found") ||
		strings.Contains(errMsg, "NotFound") ||
		strings.Contains(errMsg, "InvalidInstanceId.NotFound") ||
		strings.Contains(errMsg, "InstanceNotFound")
}
