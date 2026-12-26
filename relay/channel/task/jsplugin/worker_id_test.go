package jsplugin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workerIdTaskPlugin declares worker_id in its channelConfig and echoes
// ctx.config into the submit body — the path the gateway worker job body is
// built from.
const workerIdTaskPlugin = `
export const meta = {
  apiVersion: 1, key: "%KEY%", name: "Worker id", version: "1.0.0", author: {name: "Test"},
  models: ["worker-video"], fetchMode: "per_task", channelTypes: [41],
  channelConfig: {type: "object", properties: {
    worker_id: {type: "string", title: {en: "Worker"}},
  }},
};
export function buildSubmitRequest(ctx) {
  return {url: ctx.baseUrl + "/submit", method: "POST", body: {config: ctx.config}};
}
export function parseSubmitResponse() { return {taskId: "up-1"}; }
export function buildQueryRequest(ctx) { return {url: ctx.baseUrl + "/tasks/" + ctx.taskId, method: "GET"}; }
export function parseTaskResult() { return {status: "SUCCESS"}; }
`

// TestWorkerIdReachesThePluginSubmitContext is the second half of the
// gateway worker-channel contract (parent item 3): a channel whose plugin
// config carries worker_id passes it through ChannelConfigFor into the
// driver's ctx.config, so the job body the plugin builds names the worker
// (the worker rejects jobs with an unknown/missing worker_id).
func TestWorkerIdReachesThePluginSubmitContext(t *testing.T) {
	useCredentialTestDB(t, &model.Channel{})
	plugin, err := pluginruntime.NewRegistry().Register(strings.ReplaceAll(workerIdTaskPlugin, "%KEY%", "task-worker-id"), pluginruntime.Options{})
	require.NoError(t, err)

	var body map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		_, _ = w.Write([]byte(`{"id":"up-1"}`))
	}))
	t.Cleanup(upstream.Close)
	baseURL := upstream.URL
	stored := &model.Channel{Type: constant.ChannelTypeTaskPlugin, Key: "sk-static", Status: common.ChannelStatusEnabled, Models: "worker-video", Group: "default", BaseURL: &baseURL}
	stored.SetSetting(dto.ChannelSettings{TaskPluginKey: "task-worker-id"})
	stored.SetOtherSettings(dto.ChannelOtherSettings{PluginConfig: json.RawMessage(`{"worker_id":"w24-0"}`)})
	require.NoError(t, model.DB.Create(stored).Error)

	info := &relaycommon.RelayInfo{
		ChannelMeta:   &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeTaskPlugin, ChannelId: stored.Id, ChannelBaseUrl: baseURL, ApiKey: "sk-static"},
		TaskRelayInfo: &relaycommon.TaskRelayInfo{},
	}
	adaptor := New(plugin)
	adaptor.Init(info)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
	c.Set("task_request", relaycommon.TaskSubmitReq{Prompt: "hello"})
	requestBody, err := adaptor.BuildRequestBody(c, info)
	require.NoError(t, err)
	resp, err := adaptor.DoRequest(c, info, requestBody)
	require.NoError(t, err)
	_ = resp.Body.Close()

	config, ok := body["config"].(map[string]any)
	require.True(t, ok, "the submit body carries the plugin config")
	assert.Equal(t, "w24-0", config["worker_id"], "worker_id passes through ChannelConfigFor into ctx.config")
}