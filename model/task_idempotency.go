package model

import (
	"database/sql/driver"
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
)

// TaskIdempotencyState is the host-level idempotent submission lifecycle
// state (gateway playbook §5.3): PENDING(channel=null) →
// DISPATCHING(channel persisted) → DISPATCHED(task_id, billing_ref) →
// SETTLED. Release and key-closure are attributes, not states: a released
// reservation stays PENDING and re-reservable, a closed key stays SETTLED
// and replays its terminal snapshot forever.
type TaskIdempotencyState string

const (
	TaskIdempotencyStatePending     TaskIdempotencyState = "PENDING"
	TaskIdempotencyStateDispatching TaskIdempotencyState = "DISPATCHING"
	TaskIdempotencyStateDispatched  TaskIdempotencyState = "DISPATCHED"
	TaskIdempotencyStateSettled     TaskIdempotencyState = "SETTLED"
)

// Attempt outcomes recorded per dispatch attempt. "rejected" is a
// deterministic rejection of that attempt (the worker answered and left no
// job row: 429 queue_full, 503 capacity_pressure, 409 sealed/digest_conflict,
// or any other answered HTTP error); "unknown" is a missing or ambiguous
// outcome (timeout, transport error, 5xx) that does NOT prove non-acceptance
// (§5.3 rule 5).
const (
	TaskIdempotencyAttemptRejected = "rejected"
	TaskIdempotencyAttemptAccepted = "accepted"
	TaskIdempotencyAttemptUnknown  = "unknown"
)

// Seal states observed from the worker seal endpoint (§4.1 3b). Seal is
// permanent; the host never unseals.
const (
	TaskIdempotencySealUnknown        = ""
	TaskIdempotencySealSealed         = "sealed"
	TaskIdempotencySealAlreadyEnqueued = "already_enqueued"
)

var ErrIdempotencyKeyExists = errors.New("idempotency key already exists")
var ErrIdempotencyFencingStale = errors.New("idempotency fencing token stale")

// TaskIdempotencyAttempt is one dispatch attempt against one channel.
type TaskIdempotencyAttempt struct {
	ChannelId int    `json:"channel_id"`
	Outcome   string `json:"outcome"`
	Code      string `json:"code,omitempty"`
	Message   string `json:"message,omitempty"`
	At        int64  `json:"at"`
}

type TaskIdempotencyAttempts []TaskIdempotencyAttempt

func (m *TaskIdempotencyAttempts) Scan(val any) error {
	bytesValue := jsonScanBytes(val)
	if len(bytesValue) == 0 {
		*m = TaskIdempotencyAttempts{}
		return nil
	}
	return common.Unmarshal(bytesValue, m)
}

func (m TaskIdempotencyAttempts) Value() (driver.Value, error) {
	// Must return string rather than []byte: under the PG simple protocol
	// []byte is encoded as bytea, and writing it to a json column triggers
	// SQLSTATE 22P02 (same rule as Properties.Value).
	b, err := common.Marshal(m)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// TaskIdempotencyRecord is one (tenant user, Idempotency-Key) submission
// lifecycle record. The unique index on (user_id, idempotency_key) is the
// atomic insert point; every owner write carries the fencing epoch and is
// rejected once a takeover has incremented it (§5.3 rule 7).
type TaskIdempotencyRecord struct {
	ID          int64 `json:"id" gorm:"primary_key;AUTO_INCREMENT"`
	CreatedAt   int64 `json:"created_at" gorm:"index"`
	UpdatedAt   int64 `json:"updated_at"`

	UserId      int    `json:"user_id" gorm:"uniqueIndex:idx_idem_tenant_key;index"`
	IdemKey     string `json:"idempotency_key" gorm:"type:varchar(191);uniqueIndex:idx_idem_tenant_key"`
	Digest      string `json:"digest" gorm:"type:varchar(64)"` // SHA256 hex of the request content
	State       TaskIdempotencyState `json:"state" gorm:"type:varchar(20);index"`

	// PublicRequestID is the stable public request id handed out at first
	// insert; when the submission dispatches, the task row reuses it so
	// SETTLED replays and key recovery always resolve the same public id.
	PublicRequestID string `json:"public_request_id" gorm:"type:varchar(64);index"`

	ChannelId int    `json:"channel_id"`
	TaskId    string `json:"task_id" gorm:"type:varchar(191);index"`
	// BillingRef is the unique accounting reference (relay RequestId) the
	// pre-consumed quota is tied to; after a crash it allows recovery or
	// reconciliation of the reservation (§5.3 rule 4).
	BillingRef string `json:"billing_ref" gorm:"type:varchar(64)"`

	FencingEpoch  int64  `json:"fencing_epoch"`
	OwnerToken    string `json:"owner_token" gorm:"type:varchar(128)"`
	LeaseExpireAt int64  `json:"lease_expire_at" gorm:"index"`
	HeartbeatAt   int64  `json:"heartbeat_at"`

	Attempts TaskIdempotencyAttempts `json:"attempts" gorm:"type:json"`

	SealState string `json:"seal_state" gorm:"type:varchar(20)"`

	// ReservedQuota plus the funding snapshot allow the sweeper or an
	// adjudication to refund an orphaned reservation without a task row.
	ReservedQuota  int    `json:"reserved_quota"`
	BillingSource  string `json:"billing_source" gorm:"type:varchar(30)"`
	SubscriptionId int    `json:"subscription_id"`
	TokenId        int    `json:"token_id"`

	ReleasedAt int64 `json:"released_at"`
	Refunded   bool  `json:"refunded"`

	// KeyClosed marks the key permanently closed by an adjudication that
	// never redispatches ((ii) forced failure, (iv) zero-candidate terminal);
	// same-key resubmissions replay the terminal snapshot (§5.3 rule 8).
	KeyClosed bool `json:"key_closed"`

	FinalStatus     string `json:"final_status" gorm:"type:varchar(20)"`
	FinalFailReason string `json:"final_fail_reason" gorm:"type:varchar(500)"`
	SettledAt       int64  `json:"settled_at"`

	// AwaitingAdjudication flags records the automatic sweeper must not
	// release (unknown-result replicas, or zero eligible candidate
	// channels); they wait for the admin adjudication path (§5.3 rules
	// 8-9). The adjudication clock starts at the last real dispatch
	// attempt; re-verification GETs do not reset it.
	AwaitingAdjudication bool   `json:"awaiting_adjudication" gorm:"index"`
	Adjudication         string `json:"adjudication" gorm:"type:varchar(20)"`
	AdjudicatedBy        int    `json:"adjudicated_by"`
	AdjudicatedAt        int64  `json:"adjudicated_at"`
}

func (TaskIdempotencyRecord) TableName() string {
	return "task_idempotency_records"
}

// GetTaskIdempotencyByKey loads one record scoped to its tenant.
func GetTaskIdempotencyByKey(userId int, idemKey string) (*TaskIdempotencyRecord, bool, error) {
	if idemKey == "" {
		return nil, false, nil
	}
	var record *TaskIdempotencyRecord
	err := DB.Where("user_id = ? AND idempotency_key = ?", userId, idemKey).First(&record).Error
	exist, err := RecordExist(err)
	if err != nil {
		return nil, false, err
	}
	return record, exist, nil
}

// GetTaskIdempotencyById loads one record by primary key.
func GetTaskIdempotencyById(id int64) (*TaskIdempotencyRecord, bool, error) {
	if id <= 0 {
		return nil, false, nil
	}
	var record *TaskIdempotencyRecord
	err := DB.First(record, "id = ?", id).Error
	exist, err := RecordExist(err)
	if err != nil {
		return nil, false, err
	}
	return record, exist, nil
}

// GetTaskIdempotencyByTaskId loads the record bound to a public task id.
func GetTaskIdempotencyByTaskId(taskId string) (*TaskIdempotencyRecord, bool, error) {
	if taskId == "" {
		return nil, false, nil
	}
	var record *TaskIdempotencyRecord
	err := DB.Where("task_id = ?", taskId).First(&record).Error
	exist, err := RecordExist(err)
	if err != nil {
		return nil, false, err
	}
	return record, exist, nil
}

// InsertTaskIdempotencyRecord atomically inserts the placeholder record.
// On a (tenant, key) collision it returns the existing record and
// ErrIdempotencyKeyExists; the reload is dialect-agnostic (no reliance on
// driver-specific unique-violation errors).
func InsertTaskIdempotencyRecord(record *TaskIdempotencyRecord) (*TaskIdempotencyRecord, error) {
	now := common.GetTimestamp()
	record.CreatedAt = now
	record.UpdatedAt = now
	if record.FencingEpoch == 0 {
		record.FencingEpoch = 1
	}
	if record.State == "" {
		record.State = TaskIdempotencyStatePending
	}
	if record.PublicRequestID == "" {
		record.PublicRequestID = GenerateTaskID()
	}
	err := DB.Create(record).Error
	if err == nil {
		return record, nil
	}
	existing, exist, loadErr := GetTaskIdempotencyByKey(record.UserId, record.IdemKey)
	if loadErr != nil {
		return nil, loadErr
	}
	if exist {
		return existing, ErrIdempotencyKeyExists
	}
	return nil, err
}

// casUpdate applies updates only while the record still matches the given
// states and fencing epoch. Returns whether this caller won the transition.
func (t *TaskIdempotencyRecord) casUpdate(fromStates []TaskIdempotencyState, epoch int64, updates map[string]any) (bool, error) {
	if len(fromStates) == 0 {
		return false, errors.New("cas update requires at least one from-state")
	}
	updates["updated_at"] = common.GetTimestamp()
	result := DB.Model(&TaskIdempotencyRecord{}).
		Where("id = ? AND fencing_epoch = ? AND state IN ?", t.ID, epoch, fromStates).
		Updates(updates)
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected == 0 {
		return false, nil
	}
	for key, value := range updates {
		applyCasUpdateToRecord(t, key, value)
	}
	return true, nil
}

func applyCasUpdateToRecord(t *TaskIdempotencyRecord, key string, value any) {
	switch key {
	case "state":
		if state, ok := value.(TaskIdempotencyState); ok {
			t.State = state
		}
	case "channel_id":
		if v, ok := value.(int); ok {
			t.ChannelId = v
		}
	case "task_id":
		if v, ok := value.(string); ok {
			t.TaskId = v
		}
	case "billing_ref":
		if v, ok := value.(string); ok {
			t.BillingRef = v
		}
	case "owner_token":
		if v, ok := value.(string); ok {
			t.OwnerToken = v
		}
	case "lease_expire_at":
		if v, ok := value.(int64); ok {
			t.LeaseExpireAt = v
		}
	case "heartbeat_at":
		if v, ok := value.(int64); ok {
			t.HeartbeatAt = v
		}
	case "seal_state":
		if v, ok := value.(string); ok {
			t.SealState = v
		}
	case "attempts":
		if v, ok := value.(TaskIdempotencyAttempts); ok {
			t.Attempts = v
		}
	case "released_at":
		if v, ok := value.(int64); ok {
			t.ReleasedAt = v
		}
	case "refunded":
		if v, ok := value.(bool); ok {
			t.Refunded = v
		}
	case "key_closed":
		if v, ok := value.(bool); ok {
			t.KeyClosed = v
		}
	case "final_status":
		if v, ok := value.(string); ok {
			t.FinalStatus = v
		}
	case "final_fail_reason":
		if v, ok := value.(string); ok {
			t.FinalFailReason = v
		}
	case "settled_at":
		if v, ok := value.(int64); ok {
			t.SettledAt = v
		}
	case "awaiting_adjudication":
		if v, ok := value.(bool); ok {
			t.AwaitingAdjudication = v
		}
	case "adjudication":
		if v, ok := value.(string); ok {
			t.Adjudication = v
		}
	case "adjudicated_by":
		if v, ok := value.(int); ok {
			t.AdjudicatedBy = v
		}
	case "adjudicated_at":
		if v, ok := value.(int64); ok {
			t.AdjudicatedAt = v
		}
	case "reserved_quota":
		if v, ok := value.(int); ok {
			t.ReservedQuota = v
		}
	case "billing_source":
		if v, ok := value.(string); ok {
			t.BillingSource = v
		}
	case "subscription_id":
		if v, ok := value.(int); ok {
			t.SubscriptionId = v
		}
	case "token_id":
		if v, ok := value.(int); ok {
			t.TokenId = v
		}
	case "fencing_epoch":
		if v, ok := value.(int64); ok {
			t.FencingEpoch = v
		}
	}
}

// TransitionCAS moves the record between lifecycle states under fencing.
func (t *TaskIdempotencyRecord) TransitionCAS(fromStates []TaskIdempotencyState, epoch int64, to TaskIdempotencyState, extra map[string]any) (bool, error) {
	updates := map[string]any{"state": to}
	for key, value := range extra {
		updates[key] = value
	}
	return t.casUpdate(fromStates, epoch, updates)
}

// MarkDispatching persists the selected channel before any network request
// goes out (§5.3 rule 4) and renews the owner lease. epoch is the caller's
// fencing token: a stale token (this owner lost the lease to a takeover) is
// reported as ErrIdempotencyFencingStale so the caller aborts the submission
// instead of dispatching as a zombie owner.
func (t *TaskIdempotencyRecord) MarkDispatching(epoch int64, channelId int, ownerToken string, leaseExpireAt int64) (bool, error) {
	now := common.GetTimestamp()
	won, err := t.casUpdate([]TaskIdempotencyState{TaskIdempotencyStatePending, TaskIdempotencyStateDispatching}, epoch, map[string]any{
		"state":           TaskIdempotencyStateDispatching,
		"channel_id":      channelId,
		"owner_token":     ownerToken,
		"lease_expire_at": leaseExpireAt,
		"heartbeat_at":    now,
	})
	if err != nil {
		return false, err
	}
	if !won {
		return false, ErrIdempotencyFencingStale
	}
	return true, nil
}

// MarkDispatched binds the persisted task, its accounting reference and the
// reserved quota snapshot to the record. epoch is the owner's fencing token.
func (t *TaskIdempotencyRecord) MarkDispatched(epoch int64, taskId, billingRef string, reservedQuota int, billingSource string, subscriptionId, tokenId int) (bool, error) {
	now := common.GetTimestamp()
	won, err := t.casUpdate([]TaskIdempotencyState{TaskIdempotencyStateDispatching}, epoch, map[string]any{
		"state":           TaskIdempotencyStateDispatched,
		"task_id":         taskId,
		"billing_ref":     billingRef,
		"reserved_quota":  reservedQuota,
		"billing_source":  billingSource,
		"subscription_id": subscriptionId,
		"token_id":        tokenId,
		"heartbeat_at":    now,
	})
	if err != nil {
		return false, err
	}
	if !won {
		return false, ErrIdempotencyFencingStale
	}
	return true, nil
}

// MarkSettled records the terminal snapshot used by SETTLED replays.
func (t *TaskIdempotencyRecord) MarkSettled(finalStatus, finalFailReason string, refunded bool) (bool, error) {
	now := common.GetTimestamp()
	won, err := t.casUpdate([]TaskIdempotencyState{TaskIdempotencyStateDispatched}, t.FencingEpoch, map[string]any{
		"state":              TaskIdempotencyStateSettled,
		"final_status":       finalStatus,
		"final_fail_reason":  finalFailReason,
		"refunded":           refunded,
		"settled_at":         now,
		"awaiting_adjudication": false,
	})
	if err != nil {
		return false, err
	}
	if !won {
		return false, ErrIdempotencyFencingStale
	}
	return true, nil
}

// RecordAttempt appends one dispatch attempt outcome under fencing. epoch is
// the caller's fencing token; a stale token means the caller already lost the
// record and its write is rejected.
func (t *TaskIdempotencyRecord) RecordAttempt(epoch int64, attempt TaskIdempotencyAttempt) (bool, error) {
	attempts := make(TaskIdempotencyAttempts, len(t.Attempts), len(t.Attempts)+1)
	copy(attempts, t.Attempts)
	attempts = append(attempts, attempt)
	won, err := t.casUpdate([]TaskIdempotencyState{
		TaskIdempotencyStatePending, TaskIdempotencyStateDispatching, TaskIdempotencyStateDispatched,
	}, epoch, map[string]any{"attempts": attempts})
	if err != nil {
		return false, err
	}
	if !won {
		return false, ErrIdempotencyFencingStale
	}
	return true, nil
}

// RenewLease heartbeats the owner lease under fencing. epoch is the owner's
// fencing token.
func (t *TaskIdempotencyRecord) RenewLease(epoch int64, leaseExpireAt int64) (bool, error) {
	now := common.GetTimestamp()
	won, err := t.casUpdate([]TaskIdempotencyState{
		TaskIdempotencyStatePending, TaskIdempotencyStateDispatching, TaskIdempotencyStateDispatched,
	}, epoch, map[string]any{
		"owner_token":     t.OwnerToken,
		"lease_expire_at": leaseExpireAt,
		"heartbeat_at":    now,
	})
	if err != nil {
		return false, err
	}
	if !won {
		return false, ErrIdempotencyFencingStale
	}
	return true, nil
}

// HasActiveLease reports whether another dispatcher currently holds a valid
// lease on the record.
func (t *TaskIdempotencyRecord) HasActiveLease(now int64) bool {
	return t.LeaseExpireAt > now
}

// TakeoverTaskIdempotencyRecord atomically takes over an unaccepted record
// whose lease has expired (§5.3 rule 7): the fencing epoch increments, the
// taker becomes the owner, and any write from the previous owner is now
// rejected. The CAS guards on the observed lease expiry and epoch, so two
// concurrent takers cannot both win. Returns the reloaded record.
func TakeoverTaskIdempotencyRecord(recordId int64, observedEpoch int64, observedLeaseExpireAt int64, newOwner string, leaseExpireAt int64) (*TaskIdempotencyRecord, bool, error) {
	now := common.GetTimestamp()
	result := DB.Model(&TaskIdempotencyRecord{}).
		Where("id = ? AND fencing_epoch = ? AND lease_expire_at = ? AND state IN ?",
			recordId, observedEpoch, observedLeaseExpireAt,
			[]TaskIdempotencyState{TaskIdempotencyStatePending, TaskIdempotencyStateDispatching}).
		Updates(map[string]any{
			"fencing_epoch":  observedEpoch + 1,
			"owner_token":    newOwner,
			"lease_expire_at": leaseExpireAt,
			"heartbeat_at":   now,
			"updated_at":     now,
		})
	if result.Error != nil {
		return nil, false, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, false, nil
	}
	var record *TaskIdempotencyRecord
	if err := DB.First(record, "id = ?", recordId).Error; err != nil {
		return nil, false, err
	}
	return record, true, nil
}

// AppendAdjudicationNote records the adjudication outcome on the record.
// Adjudication touches billing only; it never seals or unseals (§5.3 rule 8).
func (t *TaskIdempotencyRecord) MarkAwaitingAdjudication(option string, adminUserId int64) (bool, error) {
	won, err := t.casUpdate([]TaskIdempotencyState{
		TaskIdempotencyStatePending, TaskIdempotencyStateDispatching, TaskIdempotencyStateDispatched,
	}, t.FencingEpoch, map[string]any{
		"awaiting_adjudication": true,
		"adjudication":          option,
		"adjudicated_by":        int(adminUserId),
		"adjudicated_at":        common.GetTimestamp(),
	})
	if err != nil {
		return false, err
	}
	return won, nil
}

// CloseKeyForAdjudication force-settles a record as FAILURE and permanently
// closes the key (adjudication options (ii) and (iv)). It is a CAS on any
// non-settled state so it races safely with concurrent terminal writers;
// the caller owns the billing refund.
func (t *TaskIdempotencyRecord) CloseKeyForAdjudication(failReason string, refunded bool) (bool, error) {
	now := common.GetTimestamp()
	won, err := t.casUpdate([]TaskIdempotencyState{
		TaskIdempotencyStatePending, TaskIdempotencyStateDispatching, TaskIdempotencyStateDispatched,
	}, t.FencingEpoch, map[string]any{
		"state":               TaskIdempotencyStateSettled,
		"final_status":        string(TaskStatusFailure),
		"final_fail_reason":   failReason,
		"refunded":            refunded,
		"key_closed":          true,
		"settled_at":          now,
		"awaiting_adjudication": false,
	})
	if err != nil {
		return false, err
	}
	return won, err
}

// MarkReservationReleased records that the reservation was released after
// the §5.3 rule 6 preconditions held; the record stays PENDING so a
// same-key request can re-reserve (new billing_ref, fresh dispatch).
func (t *TaskIdempotencyRecord) MarkReservationReleased(refunded bool) (bool, error) {
	won, err := t.casUpdate([]TaskIdempotencyState{
		TaskIdempotencyStatePending, TaskIdempotencyStateDispatching,
	}, t.FencingEpoch, map[string]any{
		"released_at": common.GetTimestamp(),
		"refunded":    refunded,
	})
	if err != nil {
		return false, err
	}
	return won, err
}

// SetSealState records the host's latest seal observation for this key on
// the original channel (§4.1 3b). Seal is permanent; the host never
// unseals, so only sealed/already_enqueued are ever written here.
func (t *TaskIdempotencyRecord) SetSealState(epoch int64, sealState string) (bool, error) {
	won, err := t.casUpdate([]TaskIdempotencyState{
		TaskIdempotencyStatePending, TaskIdempotencyStateDispatching, TaskIdempotencyStateDispatched,
	}, epoch, map[string]any{"seal_state": sealState})
	if err != nil {
		return false, err
	}
	if !won {
		return false, ErrIdempotencyFencingStale
	}
	return true, nil
}

// MarkRefunded records that the reservation was returned to the tenant.
func (t *TaskIdempotencyRecord) MarkRefunded() (bool, error) {
	won, err := t.casUpdate([]TaskIdempotencyState{
		TaskIdempotencyStatePending, TaskIdempotencyStateDispatching, TaskIdempotencyStateDispatched,
	}, t.FencingEpoch, map[string]any{"refunded": true})
	if err != nil {
		return false, err
	}
	return won, nil
}

// FlagAwaitingAdjudication is the epoch-free safety path: when an owner's
// write is rejected because its lease expired mid-flight (its task row may
// already exist), the record must stop being releasable instead of being
// silently corrected. It only ever adds the awaiting flag.
func (t *TaskIdempotencyRecord) FlagAwaitingAdjudication() error {
	result := DB.Model(&TaskIdempotencyRecord{}).
		Where("id = ? AND state IN ?", t.ID, []TaskIdempotencyState{
			TaskIdempotencyStatePending, TaskIdempotencyStateDispatching, TaskIdempotencyStateDispatched,
		}).
		Updates(map[string]any{
			"awaiting_adjudication": true,
			"updated_at":            common.GetTimestamp(),
		})
	return result.Error
}

// ResetForResubmission re-reserves a released record (§5.3 rule 6(d)): the
// reservation is new (fresh billing_ref on the next dispatch, epoch bumped),
// the old one is not revived, and the attempt history stays for audit.
func ResetForResubmission(recordId int64, observedEpoch int64, newOwner string, leaseExpireAt int64) (*TaskIdempotencyRecord, bool, error) {
	now := common.GetTimestamp()
	result := DB.Model(&TaskIdempotencyRecord{}).
		Where("id = ? AND fencing_epoch = ? AND state = ? AND released_at > 0",
			recordId, observedEpoch, TaskIdempotencyStatePending).
		Updates(map[string]any{
			"fencing_epoch":   observedEpoch + 1,
			"owner_token":     newOwner,
			"lease_expire_at": leaseExpireAt,
			"heartbeat_at":    now,
			"released_at":     0,
			"channel_id":      0,
			"task_id":         "",
			"billing_ref":     "",
			"reserved_quota":  0,
			"updated_at":      now,
		})
	if result.Error != nil {
		return nil, false, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, false, nil
	}
	var record *TaskIdempotencyRecord
	if err := DB.First(record, "id = ?", recordId).Error; err != nil {
		return nil, false, err
	}
	return record, true, nil
}

// ListAdjudicationRecords returns records the admin adjudication endpoints
// surface: anything awaiting adjudication plus unaccepted records whose
// lease has expired (the result-unknown population).
func ListAdjudicationRecords(limit int) ([]*TaskIdempotencyRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var records []*TaskIdempotencyRecord
	err := DB.
		Where("state IN ? OR awaiting_adjudication = ?",
			[]TaskIdempotencyState{TaskIdempotencyStatePending, TaskIdempotencyStateDispatching}, true).
		Order("updated_at ASC").Limit(limit).Find(&records).Error
	if err != nil {
		return nil, err
	}
	return records, nil
}

// ListSweepCandidates returns unaccepted records whose lease expired and
// which have not been touched for the given staleness window; the sweeper
// evaluates release preconditions on each.
func ListSweepCandidates(staleBefore int64, limit int) ([]*TaskIdempotencyRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var records []*TaskIdempotencyRecord
	err := DB.
		Where("state IN ? AND lease_expire_at <= ? AND updated_at <= ? AND awaiting_adjudication = ? AND released_at = 0",
			[]TaskIdempotencyState{TaskIdempotencyStatePending, TaskIdempotencyStateDispatching},
			common.GetTimestamp(), staleBefore, false).
		Order("updated_at ASC").Limit(limit).Find(&records).Error
	if err != nil {
		return nil, err
	}
	return records, nil
}

// CountEligibleTaskPluginChannels counts enabled task-plugin channels that
// could serve a resubmission. Sealed candidates are excluded by the caller
// (seal state is per (worker, tenant, key) and only the host's own seal
// observations are known here).
func CountEligibleTaskPluginChannels() (int64, error) {
	var count int64
	err := DB.Model(&Channel{}).
		Where("type = ? AND status = ?", constant.ChannelTypeTaskPlugin, common.ChannelStatusEnabled).
		Count(&count).Error
	return count, err
}
