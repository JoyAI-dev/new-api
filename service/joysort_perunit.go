package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Per-unit billing for the JoySort model set (playbook gateway-redesign-v2
// §3.1/§7 step 3): a plugin's extractUsageOnComplete reports usage facts
// (delivered image count, actual seconds, audio seconds, characters);
// the host resolves a ModelPrice and charges ceil(units × price ×
// QuotaPerUnit), exactly once, in one DB transaction with the settlement
// ledger row. Token-billed chat models never take this path.

const (
	PerUnitImageCount   = "image_count"
	PerUnitSeconds      = "seconds"
	PerUnitAudioSeconds = "audio_seconds"
	PerUnitCharacters   = "characters"
	PerUnitOnce         = "once"
)

// ErrAlreadySettled is returned when a task already has a settlement row.
var ErrAlreadySettled = errors.New("task already settled")

// perUnitModels maps JoySort public model names to their billing unit.
// Chat models are absent: they bill by token ratio.
var perUnitModels = map[string]string{
	"qwen-image-2.1":      PerUnitImageCount,
	"minimax-h3-image":    PerUnitImageCount,
	"unlimited-svg":       PerUnitImageCount,
	"v100-qwen-image-2.1": PerUnitImageCount,
	"v100-h3-image":       PerUnitImageCount,
	"minimax-h3-video":    PerUnitSeconds,
	"v100-h3-video":       PerUnitSeconds,
	"hi3d":                PerUnitOnce,
	"qwen3-asr-1.7b":      PerUnitAudioSeconds,
	"dictate-polish":      PerUnitAudioSeconds,
	"voxcpm2":             PerUnitCharacters,
	"cosyvoice3":          PerUnitCharacters,
}

// IsPerUnitModel reports whether model bills per unit instead of by tokens.
func IsPerUnitModel(modelName string) bool {
	_, ok := perUnitModels[modelName]
	return ok
}

// PerUnitKindForModel returns the billing unit kind for a per-unit model.
func PerUnitKindForModel(modelName string) (string, bool) {
	kind, ok := perUnitModels[modelName]
	return kind, ok
}

// IsAudioPerUnitModel reports whether a synchronous type-1 model bills
// per unit from upstream audio facts (ASR / TTS / dictate-polish).
func IsAudioPerUnitModel(modelName string) bool {
	switch modelName {
	case "qwen3-asr-1.7b", "dictate-polish", "voxcpm2", "cosyvoice3":
		return true
	}
	return false
}

// ComputePerUnitQuota converts units at a USD unit price to integer quota,
// rounding up: ceil(units × priceUSD × QuotaPerUnit × groupRatio).
func ComputePerUnitQuota(units float64, priceUSD, groupRatio float64) (int, error) {
	if math.IsNaN(units) || math.IsInf(units, 0) || units < 0 {
		return 0, fmt.Errorf("per-unit units must be a finite non-negative number")
	}
	if math.IsNaN(priceUSD) || math.IsInf(priceUSD, 0) || priceUSD < 0 {
		return 0, fmt.Errorf("per-unit price must be a finite non-negative number")
	}
	if groupRatio <= 0 || math.IsNaN(groupRatio) || math.IsInf(groupRatio, 0) {
		groupRatio = 1
	}
	if common.QuotaPerUnit <= 0 {
		return 0, fmt.Errorf("QuotaPerUnit is not configured")
	}
	return int(math.Ceil(units * priceUSD * common.QuotaPerUnit * groupRatio)), nil
}

// NormalizeVideoResolution normalizes a resolution fact to "480p"/"768p".
func NormalizeVideoResolution(resolution string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(resolution)) {
	case "480p", "480":
		return "480p", true
	case "768p", "768":
		return "768p", true
	}
	return "", false
}

// SelectModelPrice resolves the ModelPrice for a model, selecting the
// resolution tier for video models: minimax-h3-video@480p ($0.05/s) and
// minimax-h3-video@768p ($0.08/s) are registered separately. A video fact
// without a known resolution is an error, never a silent base-price guess.
func SelectModelPrice(modelName, resolution string) (price float64, priceKey string, err error) {
	if normalized, ok := NormalizeVideoResolution(resolution); ok {
		tierKey := modelName + "@" + normalized
		if price, found := ratio_setting.GetModelPrice(tierKey, false); found {
			return price, tierKey, nil
		}
		return 0, "", fmt.Errorf("no ModelPrice tier %q for resolution %q", tierKey, resolution)
	}
	if resolution != "" {
		return 0, "", fmt.Errorf("unknown video resolution %q for model %q", resolution, modelName)
	}
	if price, found := ratio_setting.GetModelPrice(modelName, false); found {
		return price, modelName, nil
	}
	return 0, "", fmt.Errorf("no ModelPrice for model %q", modelName)
}

func factNumber(facts map[string]any, keys ...string) (float64, bool) {
	for _, key := range keys {
		if value, ok := facts[key]; ok {
			switch number := value.(type) {
			case float64:
				if !math.IsNaN(number) && !math.IsInf(number, 0) && number >= 0 {
					return number, true
				}
			case int:
				if number >= 0 {
					return float64(number), true
				}
			case int64:
				if number >= 0 {
					return float64(number), true
				}
			case string:
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(number), 64); err == nil && parsed >= 0 {
					return parsed, true
				}
			}
		}
	}
	return 0, false
}

// ExtractPerUnitFacts pulls (kind, units, resolution) from usage facts.
// The kind comes from the task's BillingContext when set, otherwise it is
// inferred: resolution present => video seconds; then characters, audio
// seconds, image count, plain seconds, and finally a single "once" charge
// for a successful task with no numeric facts (hi3d).
func ExtractPerUnitFacts(facts map[string]any, forcedKind string) (kind string, units float64, resolution string, ok bool) {
	if facts == nil {
		facts = map[string]any{}
	}
	if resolutionValue, exists := facts["resolution"]; exists {
		if text, isString := resolutionValue.(string); isString {
			resolution = text
		}
	}
	if forcedKind == PerUnitSeconds || resolution != "" {
		if value, found := factNumber(facts, "duration_seconds", "durationSeconds", "duration", "seconds"); found {
			return PerUnitSeconds, value, resolution, true
		}
		if forcedKind == PerUnitSeconds {
			return "", 0, resolution, false
		}
	}
	switch forcedKind {
	case PerUnitImageCount:
		if value, found := factNumber(facts, "image_count", "delivered_count", "count", "n", "num_images", "images"); found {
			return PerUnitImageCount, value, resolution, true
		}
		return "", 0, resolution, false
	case PerUnitAudioSeconds:
		if value, found := factNumber(facts, "audio_seconds", "audio_duration", "duration_seconds", "duration", "seconds"); found {
			return PerUnitAudioSeconds, value, resolution, true
		}
		return "", 0, resolution, false
	case PerUnitCharacters:
		if value, found := factNumber(facts, "characters", "char_count", "character_count", "text_length"); found {
			return PerUnitCharacters, value, resolution, true
		}
		return "", 0, resolution, false
	case PerUnitOnce:
		return PerUnitOnce, 1, resolution, true
	}
	if value, found := factNumber(facts, "characters", "char_count", "character_count"); found {
		return PerUnitCharacters, value, resolution, true
	}
	if value, found := factNumber(facts, "audio_seconds", "audio_duration"); found {
		return PerUnitAudioSeconds, value, resolution, true
	}
	if value, found := factNumber(facts, "image_count", "delivered_count", "count", "n", "num_images"); found {
		return PerUnitImageCount, value, resolution, true
	}
	if value, found := factNumber(facts, "duration_seconds", "duration", "seconds"); found {
		return PerUnitSeconds, value, resolution, true
	}
	return "", 0, resolution, false
}

// ResolvePerUnitCharge prices usage facts for a task. Returns the settled
// absolute quota and the charge details for the ledger.
func ResolvePerUnitCharge(task *model.Task, facts map[string]any) (quota int, kind string, units float64, price float64, err error) {
	if task == nil {
		return 0, "", 0, 0, fmt.Errorf("task is required")
	}
	bc := task.PrivateData.BillingContext
	modelName := task.Properties.OriginModelName
	groupRatio := 1.0
	if bc != nil {
		if bc.OriginModelName != "" {
			modelName = bc.OriginModelName
		}
		if bc.GroupRatio > 0 {
			groupRatio = bc.GroupRatio
		}
	}
	if modelName == "" {
		return 0, "", 0, 0, fmt.Errorf("task model name is missing")
	}
	kind, units, resolution, found := ExtractPerUnitFacts(facts, perUnitKindHint(bc, modelName))
	if !found {
		return 0, "", 0, 0, fmt.Errorf("no usable per-unit fact for model %q", modelName)
	}
	// ASR bills per minute: the registered ModelPrice is $/min, so convert
	// seconds to minutes before pricing (ceil happens in quota conversion).
	if kind == PerUnitAudioSeconds {
		units = units / 60
	}
	price, _, err = SelectModelPrice(modelName, resolution)
	if err != nil {
		return 0, kind, units, 0, err
	}
	quota, err = ComputePerUnitQuota(units, price, groupRatio)
	if err != nil {
		return 0, kind, units, price, err
	}
	return quota, kind, units, price, nil
}

func perUnitKindHint(bc *model.TaskBillingContext, modelName string) string {
	if bc != nil && bc.UnitKind != "" {
		return bc.UnitKind
	}
	if kind, ok := perUnitModels[modelName]; ok {
		return kind
	}
	return ""
}

// SettlePerUnitTaskOnComplete charges a successful task by its
// extractUsageOnComplete facts. The settlement row, the wallet delta and
// the task quota are written in one DB transaction; a duplicate callback
// hits the unique bill key and returns ErrAlreadySettled without charging.
// Failure tasks are not settled here: the caller refunds the pre-consumed
// quota. Returns (charged, err); charged=false with err=nil means the
// task was already settled.
func SettlePerUnitTaskOnComplete(ctx context.Context, task *model.Task, facts map[string]any) (bool, error) {
	if task == nil {
		return false, fmt.Errorf("task is required")
	}
	if task.Status != model.TaskStatusSuccess {
		return false, fmt.Errorf("per-unit settlement requires a successful task, got %s", task.Status)
	}
	actualQuota, kind, units, price, err := ResolvePerUnitCharge(task, facts)
	if err != nil {
		return false, err
	}
	preConsumed := task.Quota
	delta := actualQuota - preConsumed
	billKey := model.BillKeyForTask(task.TaskID)

	txErr := model.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing model.TaskSettlement
		if err := tx.Where("bill_key = ?", billKey).First(&existing).Error; err == nil {
			return ErrAlreadySettled
		} else if err != gorm.ErrRecordNotFound {
			return err
		}
		row := model.TaskSettlement{
			BillKey:   billKey,
			TaskID:    task.TaskID,
			UserId:    task.UserId,
			ChannelId: task.ChannelId,
			ModelName: task.Properties.OriginModelName,
			UnitKind:  kind,
			Units:     units,
			UnitPrice: price,
			Quota:     actualQuota,
			CreatedAt: common.GetTimestamp(),
		}
		if bc := task.PrivateData.BillingContext; bc != nil && bc.OriginModelName != "" {
			row.ModelName = bc.OriginModelName
		}
		if err := tx.Create(&row).Error; err != nil {
			if model.IsDuplicateSettlementError(err) {
				return ErrAlreadySettled
			}
			return err
		}
		if delta != 0 {
			if err := tx.Model(&model.User{}).Where("id = ?", task.UserId).
				Updates(map[string]any{
					"quota":      gorm.Expr("quota - ?", delta),
					"used_quota": gorm.Expr("used_quota + ?", delta),
				}).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.Channel{}).Where("id = ?", task.ChannelId).
				Update("used_quota", gorm.Expr("used_quota + ?", delta)).Error; err != nil {
				return err
			}
		}
		return tx.Model(&model.Task{}).Where("id = ?", task.ID).Update("quota", actualQuota).Error
	})
	if errors.Is(txErr, ErrAlreadySettled) {
		return false, nil
	}
	if txErr != nil {
		return false, txErr
	}
	if delta != 0 {
		taskAdjustTokenQuota(ctx, task, delta)
	}
	task.Quota = actualQuota
	if delta != 0 {
		logger.LogInfo(ctx, common.LogText("task %s per-unit settled: kind=%s units=%g price=%g actual=%s delta=%s",
			task.TaskID, kind, units, price, logger.LogQuota(actualQuota), logger.LogQuota(delta)))
	}
	return true, nil
}

// ComputePerUnitQuotaForModel prices usage facts for a model directly,
// without a persisted task (immediate submit results).
func ComputePerUnitQuotaForModel(modelName string, facts map[string]any, groupRatio float64) (int, string, float64, error) {
	kind, units, resolution, found := ExtractPerUnitFacts(facts, perUnitKindHint(nil, modelName))
	if !found {
		return 0, "", 0, fmt.Errorf("no usable per-unit fact for model %q", modelName)
	}
	if kind == PerUnitAudioSeconds {
		units = units / 60
	}
	price, _, err := SelectModelPrice(modelName, resolution)
	if err != nil {
		return 0, kind, units, err
	}
	quota, err := ComputePerUnitQuota(units, price, groupRatio)
	if err != nil {
		return 0, kind, units, err
	}
	return quota, kind, units, nil
}

// PostPerUnitAudioConsumeQuota settles a synchronous type-1 audio model
// (ASR/TTS/dictate-polish) from extracted audio facts against ModelPrice,
// then records the consume log. Callers fall back to the ratio-based
// audio path when fact extraction fails.
func PostPerUnitAudioConsumeQuota(c *gin.Context, info *relaycommon.RelayInfo, kind string, units float64) error {
	modelName := info.GetBillingModelName()
	price, _, err := SelectModelPrice(modelName, "")
	if err != nil {
		return err
	}
	if kind == PerUnitAudioSeconds {
		units = units / 60
	}
	groupRatio := 1.0
	if info.PriceData.GroupRatioInfo.GroupRatio > 0 {
		groupRatio = info.PriceData.GroupRatioInfo.GroupRatio
	}
	quota, err := ComputePerUnitQuota(units, price, groupRatio)
	if err != nil {
		return err
	}
	if err := SettleBilling(c, info, quota); err != nil {
		return err
	}
	model.UpdateUserUsedQuotaAndRequestCount(info.UserId, quota)
	model.UpdateChannelUsedQuota(info.ChannelId, quota)
	other := model.NewLogOther()
	other.SetPublic("model_price", price)
	other.SetPublic("per_unit_kind", kind)
	other.SetPublic("per_unit_units", units)
	model.RecordConsumeLog(c, info.UserId, model.RecordConsumeLogParams{
		ChannelId: info.ChannelId,
		ModelName: modelName,
		TokenName: c.GetString("token_name"),
		Quota:     quota,
		Content:   []*common.Message{common.NewMessage("Per-unit audio billing: {{kind}} {{units}}", map[string]any{"kind": kind, "units": units})},
		TokenId:   info.TokenId,
		Group:     info.UsingGroup,
		Other:     other,
	})
	return nil
}
