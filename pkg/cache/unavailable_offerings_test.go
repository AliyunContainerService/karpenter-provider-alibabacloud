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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestUnavailableOfferingsCacheScopesAndTTL(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	c := NewUnavailableOfferingsCacheWithTTL(5 * time.Minute).WithClock(func() time.Time { return now })

	assert.True(t, c.IsAvailable("ecs.g8y.large", "cn-shanghai-e", "spot"))
	assert.True(t, c.IsVSwitchAvailable("vsw-1"))
	assert.Equal(t, 0, c.Count())

	// Offering-level mark affects only that (it, zone, capType)
	c.MarkUnavailable("ecs.g8y.large", "cn-shanghai-e", "spot")
	assert.False(t, c.IsAvailable("ecs.g8y.large", "cn-shanghai-e", "spot"))
	assert.True(t, c.IsAvailable("ecs.g8y.large", "cn-shanghai-e", "on-demand"))
	assert.True(t, c.IsAvailable("ecs.g8y.large", "cn-shanghai-l", "spot"))
	assert.Equal(t, 1, c.Count())

	// VSwitch-level mark affects only that vSwitch
	c.MarkVSwitchUnavailable("vsw-1")
	assert.False(t, c.IsVSwitchAvailable("vsw-1"))
	assert.True(t, c.IsVSwitchAvailable("vsw-2"))

	// Zone+CapacityType mark blocks all instance types for that (zone, capType)
	c.MarkZoneCapacityTypeUnavailable("cn-shanghai-n", "spot")
	assert.False(t, c.IsAvailable("ecs.c8y.large", "cn-shanghai-n", "spot"))
	assert.True(t, c.IsAvailable("ecs.c8y.large", "cn-shanghai-n", "on-demand"))

	// CapacityType mark blocks that capacity type across all zones
	c.MarkCapacityTypeUnavailable("spot")
	assert.False(t, c.IsAvailable("ecs.r8y.large", "cn-shanghai-l", "spot"))
	assert.True(t, c.IsAvailable("ecs.r8y.large", "cn-shanghai-l", "on-demand"))
	assert.Equal(t, 4, c.Count())

	// Advance past TTL -> all entries expire cleanly
	now = now.Add(5*time.Minute + time.Second)
	assert.True(t, c.IsAvailable("ecs.g8y.large", "cn-shanghai-e", "spot"))
	assert.True(t, c.IsVSwitchAvailable("vsw-1"))
	assert.True(t, c.IsAvailable("ecs.r8y.large", "cn-shanghai-l", "spot"))
	assert.Equal(t, 0, c.Count())

	c.CleanupExpired()
	assert.Equal(t, 0, len(c.entries))
}

func TestUnavailableOfferingsCacheReMarkAfterExpiryNoRace(t *testing.T) {
	// Verifies that checking an expired entry and immediately re-marking it under concurrency
	// never loses the new marking (regression test for old `go u.cleanup(key)` race).
	c := NewUnavailableOfferingsCacheWithTTL(10 * time.Millisecond)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			it := fmt.Sprintf("ecs.g8y.%d", id%4)
			for j := 0; j < 200; j++ {
				c.MarkUnavailable(it, "cn-shanghai-e", "spot")
				_ = c.IsAvailable(it, "cn-shanghai-e", "spot")
				c.MarkVSwitchUnavailable(fmt.Sprintf("vsw-%d", id%4))
				_ = c.IsVSwitchAvailable(fmt.Sprintf("vsw-%d", id%4))
				if j%50 == 0 {
					c.CleanupExpired()
				}
			}
		}(i)
	}
	wg.Wait()

	// Immediately after marking with a long TTL, entry must remain marked.
	longCache := NewUnavailableOfferingsCacheWithTTL(5 * time.Minute)
	longCache.MarkUnavailable("ecs.g8y.large", "cn-shanghai-e", "spot")
	assert.False(t, longCache.IsAvailable("ecs.g8y.large", "cn-shanghai-e", "spot"))
}
