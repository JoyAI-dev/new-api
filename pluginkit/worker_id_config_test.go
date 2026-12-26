package pluginkit

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWorkerIdRequiredChannelConfig is the gateway worker-channel contract
// test (parent item 3): a plugin whose channelConfig schema declares
// worker_id as required rejects a channel config that omits it at the
// channel-save gate (normalizePluginConfig → ValidateChannelConfig), and a
// config carrying it is preserved verbatim through ChannelConfigFor — the
// source the task-plugin adaptor feeds into the plugin's ctx.config, which
// the worker job body is built from (the worker rejects jobs without a
// known worker_id).
func TestWorkerIdRequiredChannelConfig(t *testing.T) {
	plugin, err := CompilePlugin(`export const meta = {`+providerMeta+`, relay: `+simpleRelay+`, channelConfig: {type: "object", properties: {
		worker_id: {type: "string", title: {en: "Worker"}},
	}, required: ["worker_id"]}};`, Options{})
	require.NoError(t, err)

	_, err = plugin.ValidateChannelConfig(nil)
	assert.ErrorContains(t, err, "worker_id is required", "a nil config must not pass a required worker_id")
	_, err = plugin.ValidateChannelConfig(json.RawMessage(`{}`))
	assert.ErrorContains(t, err, "worker_id is required", "an empty config must not pass a required worker_id")
	_, err = plugin.ValidateChannelConfig(json.RawMessage(`{"other":"x"}`))
	assert.ErrorContains(t, err, "worker_id is required", "undeclared keys do not satisfy the requirement")

	stored, err := plugin.ValidateChannelConfig(json.RawMessage(`{"worker_id":"w24-0","undeclared":1}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"worker_id":"w24-0"}`, string(stored), "worker_id survives validation, undeclared keys dropped")

	assert.JSONEq(t, `{"worker_id":"w24-0"}`, string(plugin.ChannelConfigFor(json.RawMessage(`{"worker_id":"w24-0"}`))),
		"worker_id passes through ChannelConfigFor into the plugin ctx.config source")
}