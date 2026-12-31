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
	"fmt"
	"syscall"
	"testing"

	"github.com/alibabacloud-go/tea/tea"
	"github.com/stretchr/testify/assert"
)

func sdkErr(code string, status int) error {
	return &tea.SDKError{
		Code:       tea.String(code),
		StatusCode: tea.Int(status),
		Message:    tea.String("ecs error: " + code),
	}
}

func TestClassifyCreateError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		want     CreateFailureClass
		wantCap  bool
	}{
		{
			name:    "NoStock SDK error",
			err:     sdkErr(ErrCodeNoStock, 403),
			want:    FailureClassOfferingUnavailable,
			wantCap: true,
		},
		{
			name:    "SpotStockNotEnough string error",
			err:     fmt.Errorf("failed: %s", ErrCodeSpotStockNotEnough),
			want:    FailureClassOfferingUnavailable,
			wantCap: true,
		},
		{
			name:    "InvalidResourceType.NotSupported",
			err:     sdkErr(ErrCodeResourceTypeNotSupported, 400),
			want:    FailureClassOfferingUnavailable,
			wantCap: true,
		},
		{
			name:    "InvalidSystemDiskCategory.ValueNotSupported is offering incompatible",
			err:     sdkErr(ErrCodeInvalidSystemDiskCategory, 400),
			want:    FailureClassOfferingIncompatible,
			wantCap: false,
		},
		{
			name:    "InvalidInstanceType.NotSupportDiskCategory string error is offering incompatible",
			err:     fmt.Errorf("failed: %s", ErrCodeInstanceTypeNotSupportDiskCat),
			want:    FailureClassOfferingIncompatible,
			wantCap: false,
		},
		{
			name:    "InvalidInstanceType.NotSupported is terminal",
			err:     sdkErr(ErrCodeInvalidInstanceType, 400),
			want:    FailureClassTerminal,
			wantCap: false,
		},
		{
			name:    "VSwitch IP not enough",
			err:     sdkErr(ErrCodeVSwitchIPNotEnough, 403),
			want:    FailureClassVSwitchIPExhausted,
			wantCap: true,
		},
		{
			name:    "Zone not on sale",
			err:     sdkErr(ErrCodeZoneNotOnSale, 403),
			want:    FailureClassZoneCapacityUnavailable,
			wantCap: true,
		},
		{
			name:    "Zone capacity type not on sale",
			err:     sdkErr(ErrCodeZoneCapacityTypeNotOnSale, 403),
			want:    FailureClassZoneCapacityUnavailable,
			wantCap: true,
		},
		{
			name:    "Spot unavailable for account",
			err:     sdkErr(ErrCodeSpotNotAvailable, 403),
			want:    FailureClassCapacityTypeUnavailable,
			wantCap: true,
		},
		{
			name:    "Spot quota exceeded allows fallback to on-demand",
			err:     sdkErr(ErrCodeQuotaExceedSpot, 403),
			want:    FailureClassCapacityTypeUnavailable,
			wantCap: true,
		},
		{
			name:    "Throttling is transient",
			err:     sdkErr(ErrCodeThrottlingUser, 400),
			want:    FailureClassTransient,
			wantCap: false,
		},
		{
			name:    "HTTP 503 is transient",
			err:     sdkErr("UnknownBackendError", 503),
			want:    FailureClassTransient,
			wantCap: false,
		},
		{
			name:    "context deadline exceeded is transient",
			err:     context.DeadlineExceeded,
			want:    FailureClassTransient,
			wantCap: false,
		},
		{
			name:    "connection reset is transient",
			err:     fmt.Errorf("read tcp: %w", syscall.ECONNRESET),
			want:    FailureClassTransient,
			wantCap: false,
		},
		{
			name:    "Forbidden.RAM is terminal",
			err:     sdkErr(ErrCodeForbiddenRAM, 403),
			want:    FailureClassTerminal,
			wantCap: false,
		},
		{
			name:    "QuotaExceed.Instance is terminal",
			err:     sdkErr(ErrCodeQuotaExceedInstance, 403),
			want:    FailureClassTerminal,
			wantCap: false,
		},
		{
			name:    "SpotPriceLimitTooLow is terminal",
			err:     sdkErr(ErrCodeSpotPriceLimitTooLow, 400),
			want:    FailureClassTerminal,
			wantCap: false,
		},
		{
			name:    "InvalidParameter subcode is terminal",
			err:     sdkErr("InvalidParameter.InstanceType", 400),
			want:    FailureClassTerminal,
			wantCap: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyCreateError(tt.err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantCap, got.IsCapacityFailure())
			assert.Equal(t, tt.wantCap, IsInsufficientCapacityError(tt.err))
		})
	}
}

func TestIsInsufficientCapacityError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"no stock", fmt.Errorf("SDKError: %s", ErrCodeNoStock), true},
		{"zone not on sale", fmt.Errorf("SDKError: %s", ErrCodeZoneNotOnSale), true},
		{"vswitch ip not enough", fmt.Errorf("SDKError: %s", ErrCodeVSwitchIPNotEnough), true},
		{
			name: "resource type not supported in zone",
			err:  fmt.Errorf("user order resource type [EcsAmountChecker (instanceType: ecs.r8y.xlarge)] not exists in [cn-hangzhou-i]: %s", ErrCodeResourceTypeNotSupported),
			want: true,
		},
		{"quota exceeded not capacity", fmt.Errorf("SDKError: %s", ErrCodeQuotaExceedInstance), false},
		{"invalid instance type not capacity", fmt.Errorf("SDKError: %s", ErrCodeInvalidInstanceType), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsInsufficientCapacityError(tt.err); got != tt.want {
				t.Errorf("IsInsufficientCapacityError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
