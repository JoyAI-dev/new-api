package model

import (
	"strings"

	"gorm.io/gorm"
)

// TaskSettlement is the per-unit settlement ledger for async tasks.
//
// One row per task, keyed by a unique BillKey derived from the public task
// ID. The row is inserted in the same DB transaction that applies the
// wallet delta and the task's settled quota, so a duplicate completion
// callback (or a second poll winner) cannot charge twice: the unique
// constraint on BillKey/TaskID makes the second insert fail and the whole
// transaction roll back. This is the "pending-settlement record with a
// unique bill key" alternative to settling inside the terminal-state
// transition itself; the terminal CAS (Task.UpdateWithStatus) already
// guarantees only one poller reaches finalization, and this ledger
// guards every other entry point (immediate results, retries).
type TaskSettlement struct {
	ID        int64  `json:"id" gorm:"primary_key;AUTO_INCREMENT"`
	BillKey   string `json:"bill_key" gorm:"type:varchar(191);uniqueIndex"`
	TaskID    string `json:"task_id" gorm:"type:varchar(191);uniqueIndex"`
	UserId    int    `json:"user_id" gorm:"index"`
	ChannelId int    `json:"channel_id" gorm:"index"`
	ModelName string `json:"model_name" gorm:"type:varchar(128)"`
	// UnitKind is one of image_count, seconds, audio_seconds, characters, once.
	UnitKind  string  `json:"unit_kind" gorm:"type:varchar(32)"`
	Units     float64 `json:"units"`
	UnitPrice float64 `json:"unit_price"` // USD per unit, resolved from ModelPrice
	Quota     int     `json:"quota"`      // absolute settled quota (not the delta)
	CreatedAt int64   `json:"created_at" gorm:"index"`
}

// BillKeyForTask is the unique bill key for a task's per-unit settlement.
func BillKeyForTask(taskID string) string {
	return "task:" + taskID + ":perunit:v1"
}

// GetTaskSettlement returns the settlement row for a task, if any.
func GetTaskSettlement(taskID string) (*TaskSettlement, bool, error) {
	var row TaskSettlement
	err := DB.Where("task_id = ?", taskID).First(&row).Error
	if err == gorm.ErrRecordNotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &row, true, nil
}

// IsDuplicateSettlementError reports whether err is a unique-constraint
// violation on the settlement ledger (i.e. this task was already settled).
func IsDuplicateSettlementError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{"unique constraint failed", "duplicate entry", "duplicate key value", "23505"} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}
