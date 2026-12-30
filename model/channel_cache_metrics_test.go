package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsEnabledModelForGroups(t *testing.T) {
	previous := group2model2channels
	channelSyncLock.Lock()
	group2model2channels = map[string]map[string][]int{
		"default": {"gpt-4o": {1}, "claude-sonnet": {2}},
		"vip":     {"gpt-4o": {3}},
	}
	channelSyncLock.Unlock()
	t.Cleanup(func() {
		channelSyncLock.Lock()
		group2model2channels = previous
		channelSyncLock.Unlock()
	})

	assert.True(t, IsEnabledModelForGroups([]string{"default"}, "gpt-4o"))
	assert.True(t, IsEnabledModelForGroups([]string{"default", "vip"}, "claude-sonnet"))
	assert.True(t, IsEnabledModelForGroups([]string{"vip"}, "gpt-4o"))
	assert.False(t, IsEnabledModelForGroups([]string{"vip"}, "claude-sonnet"))
	assert.False(t, IsEnabledModelForGroups([]string{"default"}, "not-a-model"))
	assert.False(t, IsEnabledModelForGroups([]string{"no-such-group"}, "gpt-4o"))
	assert.False(t, IsEnabledModelForGroups(nil, "gpt-4o"))
	assert.False(t, IsEnabledModelForGroups([]string{"default"}, ""))
}
