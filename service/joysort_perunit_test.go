package service

import (
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setTestModelPrices(t *testing.T, prices string) {
	t.Helper()
	original, err := common.Marshal(ratio_setting.GetModelPriceCopy())
	require.NoError(t, err)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices))
	t.Cleanup(func() {
		_ = ratio_setting.UpdateModelPriceByJSONString(string(original))
	})
}

func seedPerUnitTask(t *testing.T, modelName string, preConsumed int) *model.Task {
	t.Helper()
	seedUser(t, 1, 1_000_000)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 1, Key: "k", Type: 61, Name: "per-unit-test"}).Error)
	kind, _ := PerUnitKindForModel(modelName)
	task := &model.Task{
		TaskID:    "task_perunit_1",
		UserId:    1,
		ChannelId: 1,
		Status:    model.TaskStatusSuccess,
		Quota:     preConsumed,
		Properties: model.Properties{
			OriginModelName: modelName,
		},
		PrivateData: model.TaskPrivateData{
			BillingContext: &model.TaskBillingContext{
				OriginModelName: modelName,
				GroupRatio:      1,
				PerUnitBilling:  true,
				UnitKind:        kind,
			},
		},
	}
	require.NoError(t, model.DB.Create(task).Error)
	return task
}

func userQuota(t *testing.T, id int) int {
	t.Helper()
	var user model.User
	require.NoError(t, model.DB.First(&user, id).Error)
	return user.Quota
}

// Playbook §3.1 balance-delta examples, exactly.
func TestComputePerUnitQuotaExamples(t *testing.T) {
	quota, err := ComputePerUnitQuota(2, 0.0058, 1)
	require.NoError(t, err)
	assert.Equal(t, 5800, quota)

	quota, err = ComputePerUnitQuota(10, 0.05, 1)
	require.NoError(t, err)
	assert.Equal(t, 250000, quota)

	quota, err = ComputePerUnitQuota(10, 0.08, 1)
	require.NoError(t, err)
	assert.Equal(t, 400000, quota)

	quota, err = ComputePerUnitQuota(100, 0.00006, 1)
	require.NoError(t, err)
	assert.Equal(t, 3000, quota)

	// 61 seconds ASR at $0.0043/min: ceil(61/60 * 0.0043 * 500000).
	quota, err = ComputePerUnitQuota(61.0/60.0, 0.0043, 1)
	require.NoError(t, err)
	assert.Equal(t, 2186, quota)
}

func TestSelectModelPriceVideoTier(t *testing.T) {
	setTestModelPrices(t, `{"minimax-h3-video@480p":0.05,"minimax-h3-video@768p":0.08}`)

	price, key, err := SelectModelPrice("minimax-h3-video", "480p")
	require.NoError(t, err)
	assert.Equal(t, 0.05, price)
	assert.Equal(t, "minimax-h3-video@480p", key)

	price, key, err = SelectModelPrice("minimax-h3-video", "768")
	require.NoError(t, err)
	assert.Equal(t, 0.08, price)
	assert.Equal(t, "minimax-h3-video@768p", key)

	_, _, err = SelectModelPrice("minimax-h3-video", "1080p")
	require.Error(t, err)

	// No resolution and no base price: refuse rather than guess.
	_, _, err = SelectModelPrice("minimax-h3-video", "")
	require.Error(t, err)
}

func TestSettlePerUnitTaskChargesOnceOnDuplicateCallback(t *testing.T) {
	truncate(t)
	setTestModelPrices(t, `{"qwen-image-2.1":0.0058}`)
	task := seedPerUnitTask(t, "qwen-image-2.1", 100)

	charged, err := SettlePerUnitTaskOnComplete(t.Context(), task, map[string]any{"image_count": float64(2)})
	require.NoError(t, err)
	assert.True(t, charged)
	// Pre-consumed 100 already taken at submit; delta 5800-100 charged once.
	assert.Equal(t, 1_000_000-(5800-100), userQuota(t, 1))
	assert.Equal(t, 5800, task.Quota)

	// Duplicate completion callback, even with different facts: no charge.
	charged, err = SettlePerUnitTaskOnComplete(t.Context(), task, map[string]any{"image_count": float64(3)})
	require.NoError(t, err)
	assert.False(t, charged)
	assert.Equal(t, 1_000_000-(5800-100), userQuota(t, 1))

	var rows []model.TaskSettlement
	require.NoError(t, model.DB.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, 5800, rows[0].Quota)
	assert.Equal(t, model.BillKeyForTask(task.TaskID), rows[0].BillKey)
}

func TestSettlePerUnitVideoTier(t *testing.T) {
	truncate(t)
	setTestModelPrices(t, `{"minimax-h3-video@480p":0.05,"minimax-h3-video@768p":0.08}`)
	task := seedPerUnitTask(t, "minimax-h3-video", 0)

	charged, err := SettlePerUnitTaskOnComplete(t.Context(), task, map[string]any{
		"duration_seconds": float64(10),
		"resolution":       "768p",
	})
	require.NoError(t, err)
	assert.True(t, charged)
	assert.Equal(t, 400000, task.Quota)
	assert.Equal(t, 1_000_000-400000, userQuota(t, 1))
}

func TestExtractAudioFactPriority(t *testing.T) {
	usage := &dto.Usage{PromptTokensDetails: dto.InputTokenDetails{AudioTokens: 42}}

	resp := &http.Response{Header: http.Header{"X-Audio-Duration": []string{"61.5"}}}
	fact, ok := ExtractAudioFact(resp, usage, nil)
	require.True(t, ok)
	assert.Equal(t, PerUnitAudioSeconds, fact.Kind)
	assert.Equal(t, 61.5, fact.Units)

	resp = &http.Response{Header: http.Header{"X-Characters": []string{"100"}}}
	fact, ok = ExtractAudioFact(resp, usage, &dto.AudioRequest{Input: "hello"})
	require.True(t, ok)
	assert.Equal(t, PerUnitCharacters, fact.Kind)
	assert.Equal(t, float64(100), fact.Units)

	fact, ok = ExtractAudioFact(nil, usage, nil)
	require.True(t, ok)
	assert.Equal(t, PerUnitAudioSeconds, fact.Kind)
	assert.Equal(t, float64(42), fact.Units)

	// TTS fallback: Unicode code points of the request input.
	fact, ok = ExtractAudioFact(nil, nil, &dto.AudioRequest{Input: "héllo"})
	require.True(t, ok)
	assert.Equal(t, PerUnitCharacters, fact.Kind)
	assert.Equal(t, float64(5), fact.Units)

	_, ok = ExtractAudioFact(nil, nil, nil)
	assert.False(t, ok)
}
