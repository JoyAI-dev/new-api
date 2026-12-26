package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// workerCancelReply is the §4.1.3 idempotent-cancel answer shape.
type workerCancelReply struct {
	JobID     string `json:"job_id"`
	Status    string `json:"status"`
	Cancelled bool   `json:"cancelled"`
	TooLate   bool   `json:"too_late"`
}

// CancelTask implements POST /v1/tasks/:key/cancel (§5.1): ownership check →
// original channel + upstream job id → worker idempotent cancel → the
// FAILURE(cancelled) mapping with exactly one refund. A too_late answer only
// means the cancel action itself triggers no refund; the task runs to its
// terminal state and settles normally (a later failure still refunds in
// full). Cancel racing completion follows §5.4: first persisted terminal
// wins, and a CAS loss never refunds twice.
func CancelTask(c *gin.Context) {
	userId := c.GetInt("id")
	taskId := c.Param("key")
	task, exists, err := model.GetByTaskId(userId, taskId)
	if err != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to query task")
		return
	}
	if !exists || task == nil {
		videoProxyError(c, http.StatusNotFound, "invalid_request_error", "Task not found")
		return
	}
	if task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
		// Already terminal: idempotent no-op, no refund, report the state.
		c.JSON(http.StatusOK, gin.H{
			"task_id":   task.TaskID,
			"status":    task.Status,
			"cancelled": false,
			"too_late":  false,
		})
		return
	}
	channel, channelErr := model.GetChannelById(task.ChannelId, true)
	if channelErr != nil || channel == nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to resolve the task channel")
		return
	}
	keys := channel.GetKeys()
	bearer := ""
	if len(keys) > 0 {
		bearer = keys[0]
	}
	client := &service.WorkerJobClient{
		BaseURL: channel.GetBaseURL(),
		Bearer:  bearer,
		Tenant:  strconv.Itoa(task.UserId),
	}
	resp, callErr := client.CancelJob(c.Request.Context(), task.GetUpstreamTaskID())
	if callErr != nil {
		logger.LogError(c, common.LogText("cancel task %s: worker call failed: %s", task.TaskID, callErr.Error()))
		videoProxyError(c, http.StatusBadGateway, "worker_unreachable", "Failed to reach the worker for cancel; retry")
		return
	}
	if resp.StatusCode == http.StatusNotFound {
		// The worker no longer knows the job (evicted/restarted). The local
		// task stays as-is; the timeout sweep settles it. A 404 proves
		// nothing about acceptance either way.
		videoProxyError(c, http.StatusNotFound, "upstream_job_not_found", "The worker no longer knows this job; the task will settle by timeout")
		return
	}
	if resp.StatusCode >= 500 {
		videoProxyError(c, http.StatusBadGateway, "worker_error", "Worker failed to process the cancel; retry")
		return
	}
	if resp.StatusCode != http.StatusOK {
		videoProxyError(c, resp.StatusCode, "worker_cancel_rejected", "Worker rejected the cancel")
		return
	}
	var reply workerCancelReply
	if err := json.Unmarshal(resp.Body, &reply); err != nil {
		videoProxyError(c, http.StatusBadGateway, "worker_error", "Unparseable worker cancel reply")
		return
	}
	if !reply.Cancelled {
		if reply.TooLate {
			c.JSON(http.StatusOK, gin.H{
				"task_id":   task.TaskID,
				"status":    task.Status,
				"cancelled": false,
				"too_late":  true,
			})
			return
		}
		// Cancel requested while the job runs: the worker interrupts when it
		// can; polling settles the task and refunds at the terminal state.
		c.JSON(http.StatusOK, gin.H{
			"task_id":          task.TaskID,
			"status":           task.Status,
			"cancelled":        false,
			"too_late":         false,
			"cancel_requested": true,
		})
		return
	}
	// cancelled: map to FAILURE + cancel reason, refund exactly once
	// (§5.1/§5.4). ForceFailTaskForAdjudication is the shared
	// force-fail+CAS+refund-once+report primitive; its comment already
	// counts cancel as a concurrent terminal writer.
	service.ForceFailTaskForAdjudication(c.Request.Context(), task, "cancelled")
	// Reload the persisted state: a concurrent terminal writer may have won
	// the CAS (§5.4), and the settle snapshot must reflect what is stored.
	if fresh, stillExists, _ := model.GetByTaskId(userId, task.TaskID); stillExists && fresh != nil {
		service.SettleIdempotencyRecordForTask(c.Request.Context(), fresh)
		task = fresh
	} else {
		service.SettleIdempotencyRecordForTask(c.Request.Context(), task)
	}
	c.JSON(http.StatusOK, gin.H{
		"task_id":   task.TaskID,
		"status":    task.Status,
		"cancelled": true,
		"too_late":  false,
	})
}

// GetTaskByIdempotencyKey implements GET /v1/tasks?key= (§3/§5.2): recovery
// by idempotency key scoped to the authenticated caller's tenant. A key
// belonging to another tenant (or no record at all) answers 404 so the
// endpoint never leaks existence.
func GetTaskByIdempotencyKey(c *gin.Context) {
	userId := c.GetInt("id")
	idemKey := strings.TrimSpace(c.Query("key"))
	if idemKey == "" {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "The key query parameter is required")
		return
	}
	record, exists, err := model.GetTaskIdempotencyByKey(userId, idemKey)
	if err != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to query task")
		return
	}
	if !exists {
		videoProxyError(c, http.StatusNotFound, "invalid_request_error", "Task not found")
		return
	}
	if record.TaskId != "" {
		if task, taskExists, taskErr := model.GetByTaskId(userId, record.TaskId); taskErr == nil && taskExists && task != nil {
			writeTaskViewJSON(c, task)
			return
		}
	}
	if record.State == model.TaskIdempotencyStateSettled {
		taskID := record.TaskId
		if taskID == "" {
			taskID = record.PublicRequestID
		}
		c.JSON(http.StatusOK, gin.H{
			"task_id":     taskID,
			"platform":    "",
			"status":      record.FinalStatus,
			"progress":    "",
			"fail_reason": record.FinalFailReason,
			"created_at":  record.CreatedAt,
			"finished_at": record.SettledAt,
		})
		return
	}
	// Still in flight (PENDING/DISPATCHING/DISPATCHED without a task row):
	// report the record state so the client knows to keep waiting.
	c.JSON(http.StatusOK, gin.H{
		"state":             record.State,
		"task_id":           record.TaskId,
		"public_request_id": record.PublicRequestID,
		"created_at":        record.CreatedAt,
	})
}

// writeTaskViewJSON renders the same task view GET /v1/tasks/:key returns.
func writeTaskViewJSON(c *gin.Context, task *model.Task) {
	createdAt := task.CreatedAt
	if createdAt == 0 {
		createdAt = task.SubmitTime
	}
	failReason := task.PublicFailReason()
	if task.Status == model.TaskStatusSuccess && task.HasLegacyResultURL() {
		failReason = ""
	}
	c.JSON(http.StatusOK, gin.H{
		"task_id":     task.TaskID,
		"platform":    task.Platform,
		"status":      task.Status,
		"progress":    task.Progress,
		"fail_reason": failReason,
		"created_at":  createdAt,
		"finished_at": task.FinishTime,
	})
}

// idempotencyRecordFromContext returns the live record the gate admitted for
// this submission, or nil when the request carried no Idempotency-Key.
func idempotencyRecordFromContext(c *gin.Context) *model.TaskIdempotencyRecord {
	record, ok := common.GetContextKeyType[*model.TaskIdempotencyRecord](c, constant.ContextKeyIdempotencyRecord)
	if !ok {
		return nil
	}
	return record
}

// idempotencyRecoveryChannelFromContext returns the channel a §5.3 rule 7c
// takeover must recover on (0 = free dispatch).
func idempotencyRecoveryChannelFromContext(c *gin.Context) int {
	id, _ := common.GetContextKeyType[int](c, constant.ContextKeyIdempotencyRecoveryChannelId)
	return id
}

// adjudicationRecordView pairs a record with its original channel for the
// admin list.
type adjudicationRecordView struct {
	*model.TaskIdempotencyRecord
	ChannelName    string `json:"channel_name,omitempty"`
	ChannelBaseURL string `json:"channel_base_url,omitempty"`
}

// ListIdempotencyRecords serves GET /api/task_idempotency/records: the
// records awaiting adjudication or stuck in PENDING/DISPATCHING, with their
// original channel, attempts, epoch, billing ref and seal state.
func ListIdempotencyRecords(c *gin.Context) {
	limit := 50
	if parsed, err := strconv.Atoi(c.Query("limit")); err == nil && parsed > 0 {
		limit = parsed
	}
	if limit > 200 {
		limit = 200
	}
	records, err := model.ListAdjudicationRecords(limit)
	if err != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to list idempotency records")
		return
	}
	views := make([]adjudicationRecordView, 0, len(records))
	for _, record := range records {
		view := adjudicationRecordView{TaskIdempotencyRecord: record}
		if record.ChannelId > 0 {
			if channel, channelErr := model.GetChannelById(record.ChannelId, false); channelErr == nil && channel != nil {
				view.ChannelName = channel.Name
				view.ChannelBaseURL = channel.GetBaseURL()
			}
		}
		views = append(views, view)
	}
	c.JSON(http.StatusOK, gin.H{"records": views, "total": len(views)})
}

// VerifyIdempotencyRecordHandler serves GET /api/task_idempotency/records/:id/verify:
// the §5.3 rule 8(iii) re-check on the record's original channel. A 404/410
// from the worker proves nothing and is reported as inconclusive.
func VerifyIdempotencyRecordHandler(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "Invalid record id")
		return
	}
	record, exists, err := model.GetTaskIdempotencyById(id)
	if err != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to load the idempotency record")
		return
	}
	if !exists {
		videoProxyError(c, http.StatusNotFound, "invalid_request_error", "Record not found")
		return
	}
	if record.ChannelId <= 0 {
		videoProxyError(c, http.StatusConflict, "no_original_channel", "The record has no persisted original channel to verify against")
		return
	}
	channel, channelErr := model.GetChannelById(record.ChannelId, true)
	if channelErr != nil || channel == nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to resolve the original channel")
		return
	}
	keys := channel.GetKeys()
	bearer := ""
	if len(keys) > 0 {
		bearer = keys[0]
	}
	client := &service.WorkerJobClient{
		BaseURL: channel.GetBaseURL(),
		Bearer:  bearer,
		Tenant:  strconv.Itoa(record.UserId),
	}
	resp, callErr := service.VerifyIdempotencyRecordOnChannel(c.Request.Context(), record, client)
	if callErr != nil {
		c.JSON(http.StatusOK, gin.H{
			"record_id":  id,
			"conclusive": false,
			"error":      callErr.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"record_id":   id,
		"conclusive":  resp.StatusCode == http.StatusOK && resp.JobID != "",
		"status_code": resp.StatusCode,
		"code":        resp.Code,
		"job_id":      resp.JobID,
		"replayed":    resp.Replay,
		"body":        string(resp.Body),
	})
}

// AdjudicateIdempotencyRecordHandler serves
// POST /api/task_idempotency/records/:id/adjudicate with {"option": "i"|"ii"|"iii"|"iv", "evidence": "..."}.
// Adjudication only touches billing and record state; it never seals (§5.3
// rule 8). Every attempt is audited, successes and refusals alike.
func AdjudicateIdempotencyRecordHandler(c *gin.Context) {
	adminId := c.GetInt("id")
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "Invalid record id")
		return
	}
	var req struct {
		Option   string `json:"option"`
		Evidence string `json:"evidence"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		videoProxyError(c, http.StatusBadRequest, "invalid_request_error", "Invalid adjudication request body")
		return
	}
	record, exists, err := model.GetTaskIdempotencyById(id)
	if err != nil {
		videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to load the idempotency record")
		return
	}
	if !exists {
		videoProxyError(c, http.StatusNotFound, "invalid_request_error", "Record not found")
		return
	}
	// (iii) without supplied evidence: run the verification on the original
	// channel first and use its answer as the evidence.
	if req.Option == service.AdjudicationVerifyFirst && strings.TrimSpace(req.Evidence) == "" {
		if record.ChannelId <= 0 {
			videoProxyError(c, http.StatusConflict, "no_original_channel", "Option (iii) requires the record's original channel")
			return
		}
		channel, channelErr := model.GetChannelById(record.ChannelId, true)
		if channelErr != nil || channel == nil {
			videoProxyError(c, http.StatusInternalServerError, "server_error", "Failed to resolve the original channel")
			return
		}
		keys := channel.GetKeys()
		bearer := ""
		if len(keys) > 0 {
			bearer = keys[0]
		}
		client := &service.WorkerJobClient{
			BaseURL: channel.GetBaseURL(),
			Bearer:  bearer,
			Tenant:  strconv.Itoa(record.UserId),
		}
		resp, callErr := service.VerifyIdempotencyRecordOnChannel(c.Request.Context(), record, client)
		if callErr != nil {
			recordIdempotencyAudit(c, adminId, id, req.Option, "", http.StatusBadGateway, false, callErr.Error())
			videoProxyError(c, http.StatusBadGateway, "worker_unreachable", "Verification failed: "+callErr.Error())
			return
		}
		req.Evidence = fmt.Sprintf("key query on channel %d: HTTP %d code=%q job_id=%q", record.ChannelId, resp.StatusCode, resp.Code, resp.JobID)
	}
	if err := service.AdjudicateIdempotencyRecord(c.Request.Context(), record, req.Option, req.Evidence, adminId); err != nil {
		recordIdempotencyAudit(c, adminId, id, req.Option, req.Evidence, http.StatusConflict, false, err.Error())
		videoProxyError(c, http.StatusConflict, "adjudication_rejected", err.Error())
		return
	}
	recordIdempotencyAudit(c, adminId, id, req.Option, req.Evidence, http.StatusOK, true, "")
	c.JSON(http.StatusOK, gin.H{"adjudicated": true, "option": req.Option, "record": record})
}

// recordIdempotencyAudit writes the operation audit entry for one
// adjudication attempt.
func recordIdempotencyAudit(c *gin.Context, adminId int, recordId int64, option, evidence string, status int, success bool, errMsg string) {
	content := fmt.Sprintf("adjudicated idempotency record %d with option %q", recordId, option)
	if evidence != "" {
		content += fmt.Sprintf("; evidence: %s", evidence)
	}
	if !success && errMsg != "" {
		content += fmt.Sprintf("; rejected: %s", errMsg)
	}
	model.RecordAuditLog(c, model.AuditLog{
		UserId:    adminId,
		ActorRole: c.GetInt("role"),
		Category:  model.AuditCategoryOperation,
		Action:    "task_idempotency_adjudicate",
		Status:    status,
		Success:   success,
		Content:   content,
		Other: model.AuditOther{
			Op: &model.AuditOperation{
				Action: "task_idempotency_adjudicate",
				Params: model.AuditFields{"record_id": recordId, "option": option, "evidence": evidence},
			},
			AdminInfo: &model.AuditAdminInfo{
				AdminID:       adminId,
				AdminUsername: c.GetString("username"),
				AdminRole:     c.GetInt("role"),
			},
		},
	})
}

// classifyIdempotencyAttempt maps a submission error onto the §5.3 rule 5
// attempt outcome: worker 4xx/429/503 answers are deterministic rejections
// (they provably left no job row); everything else (5xx, transport, host-
// local failures that may or may not have reached the worker) is unknown
// and holds the record for recovery or adjudication.
func classifyIdempotencyAttempt(taskErr *dto.TaskError) (string, string) {
	if taskErr == nil {
		return model.TaskIdempotencyAttemptAccepted, ""
	}
	code := taskErr.Code
	if taskErr.LocalError {
		return model.TaskIdempotencyAttemptUnknown, code
	}
	switch {
	case taskErr.StatusCode == http.StatusTooManyRequests,
		taskErr.StatusCode == http.StatusServiceUnavailable,
		taskErr.StatusCode == http.StatusConflict,
		taskErr.StatusCode >= 400 && taskErr.StatusCode < 500:
		return model.TaskIdempotencyAttemptRejected, code
	default:
		return model.TaskIdempotencyAttemptUnknown, code
	}
}