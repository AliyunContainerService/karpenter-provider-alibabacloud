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

package cache

import (
	"fmt"
	"sync"
	"time"
)

const (
	defaultUnavailableTTL = 5 * time.Minute
	pruneThreshold        = 256
)

// UnavailableOfferingsCache tracks temporarily unavailable offerings, vSwitches,
// zone+capacityType combinations, and capacity types after ECS capacity failures.
type UnavailableOfferingsCache struct {
	mu      sync.RWMutex
	entries map[string]time.Time
	ttl     time.Duration
	now     func() time.Time
}

// NewUnavailableOfferingsCache creates a new unavailable offerings cache with the default 5m TTL.
func NewUnavailableOfferingsCache() *UnavailableOfferingsCache {
	return NewUnavailableOfferingsCacheWithTTL(defaultUnavailableTTL)
}

// NewUnavailableOfferingsCacheWithTTL creates a new unavailable offerings cache with the given TTL.
func NewUnavailableOfferingsCacheWithTTL(ttl time.Duration) *UnavailableOfferingsCache {
	if ttl <= 0 {
		ttl = defaultUnavailableTTL
	}
	return &UnavailableOfferingsCache{
		entries: make(map[string]time.Time),
		ttl:     ttl,
		now:     time.Now,
	}
}

// WithClock overrides the clock function used for TTL evaluation (intended for tests).
func (u *UnavailableOfferingsCache) WithClock(now func() time.Time) *UnavailableOfferingsCache {
	if now == nil {
		return u
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.now = now
	return u
}

// MarkUnavailable marks an (instanceType, zone, capacityType) offering as temporarily unavailable.
func (u *UnavailableOfferingsCache) MarkUnavailable(instanceType, zone, capacityType string) {
	if u == nil || instanceType == "" || zone == "" || capacityType == "" {
		return
	}
	u.markKey(offeringKey(instanceType, zone, capacityType))
}

// MarkVSwitchUnavailable marks a vSwitch as temporarily unavailable (e.g. IP exhaustion).
func (u *UnavailableOfferingsCache) MarkVSwitchUnavailable(vswitchID string) {
	if u == nil || vswitchID == "" {
		return
	}
	u.markKey(vswitchKey(vswitchID))
}

// MarkZoneCapacityTypeUnavailable marks all offerings for (zone, capacityType) as unavailable.
func (u *UnavailableOfferingsCache) MarkZoneCapacityTypeUnavailable(zone, capacityType string) {
	if u == nil || zone == "" || capacityType == "" {
		return
	}
	u.markKey(zoneCapacityTypeKey(zone, capacityType))
}

// MarkCapacityTypeUnavailable marks an entire capacityType (e.g. "spot") as unavailable.
func (u *UnavailableOfferingsCache) MarkCapacityTypeUnavailable(capacityType string) {
	if u == nil || capacityType == "" {
		return
	}
	u.markKey(capacityTypeKey(capacityType))
}

// IsAvailable checks whether an (instanceType, zone, capacityType) offering is available,
// accounting for offering-level, zone+capacityType-level, and capacityType-level markings.
func (u *UnavailableOfferingsCache) IsAvailable(instanceType, zone, capacityType string) bool {
	if u == nil {
		return true
	}
	u.mu.RLock()
	defer u.mu.RUnlock()

	now := u.now()
	if u.isMarkedLocked(offeringKey(instanceType, zone, capacityType), now) {
		return false
	}
	if u.isMarkedLocked(zoneCapacityTypeKey(zone, capacityType), now) {
		return false
	}
	if u.isMarkedLocked(capacityTypeKey(capacityType), now) {
		return false
	}
	return true
}

// IsVSwitchAvailable checks whether a specific vSwitch is available.
func (u *UnavailableOfferingsCache) IsVSwitchAvailable(vswitchID string) bool {
	if u == nil || vswitchID == "" {
		return true
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	return !u.isMarkedLocked(vswitchKey(vswitchID), u.now())
}

// IsZoneCapacityTypeAvailable checks whether a (zone, capacityType) is available.
func (u *UnavailableOfferingsCache) IsZoneCapacityTypeAvailable(zone, capacityType string) bool {
	if u == nil || zone == "" || capacityType == "" {
		return true
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	now := u.now()
	return !u.isMarkedLocked(zoneCapacityTypeKey(zone, capacityType), now) &&
		!u.isMarkedLocked(capacityTypeKey(capacityType), now)
}

// IsCapacityTypeAvailable checks whether a capacityType is available.
func (u *UnavailableOfferingsCache) IsCapacityTypeAvailable(capacityType string) bool {
	if u == nil || capacityType == "" {
		return true
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	return !u.isMarkedLocked(capacityTypeKey(capacityType), u.now())
}

func (u *UnavailableOfferingsCache) markKey(key string) {
	u.mu.Lock()
	defer u.mu.Unlock()

	now := u.now()
	if len(u.entries) >= pruneThreshold {
		for k, expiry := range u.entries {
			if !now.Before(expiry) {
				delete(u.entries, k)
			}
		}
	}
	u.entries[key] = now.Add(u.ttl)
}

func (u *UnavailableOfferingsCache) isMarkedLocked(key string, now time.Time) bool {
	expiry, exists := u.entries[key]
	if !exists {
		return false
	}
	return now.Before(expiry)
}

// Flush removes all unavailable markings.
func (u *UnavailableOfferingsCache) Flush() {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.entries = make(map[string]time.Time)
}

// Count returns the number of currently active (non-expired) unavailable markings.
func (u *UnavailableOfferingsCache) Count() int {
	if u == nil {
		return 0
	}
	u.mu.RLock()
	defer u.mu.RUnlock()
	now := u.now()
	count := 0
	for _, expiry := range u.entries {
		if now.Before(expiry) {
			count++
		}
	}
	return count
}

// CleanupExpired removes all expired entries.
func (u *UnavailableOfferingsCache) CleanupExpired() {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()

	now := u.now()
	for key, expiryTime := range u.entries {
		if !now.Before(expiryTime) {
			delete(u.entries, key)
		}
	}
}

func offeringKey(instanceType, zone, capacityType string) string {
	return fmt.Sprintf("offering:%s:%s:%s", instanceType, zone, capacityType)
}

func vswitchKey(vswitchID string) string {
	return fmt.Sprintf("vswitch:%s", vswitchID)
}

func zoneCapacityTypeKey(zone, capacityType string) string {
	return fmt.Sprintf("zone-cap:%s:%s", zone, capacityType)
}

func capacityTypeKey(capacityType string) string {
	return fmt.Sprintf("cap-type:%s", capacityType)
}
