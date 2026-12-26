package middleware

import (
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// IdempotencyKeyHeader is the opt-in header that engages the host-level
// idempotent submission lifecycle (playbook §5.3). A submission without it
// flows through exactly as before this patch.
const IdempotencyKeyHeader = "Idempotency-Key"

// TaskIdempotencyGate runs the §5.3 decision for one task submission. It is
// opt-in per request: when the Idempotency-Key header is absent the request
// continues untouched (no record, no lease, no replay). When present it
// resolves the record for (authenticated tenant, key, request digest) and:
//
//   - dispatch      → admits the submission and hands the live record to the
//                     downstream hooks via the request context;
//   - replay_task   → returns the already-persisted task view (200);
//   - replay_terminal → returns the terminal snapshot for a settled record
//     that has no task row (200);
//   - conflict      → 409, the key was reused with different content;
//   - in_flight     → 409 request_in_flight, an active owner lease exists.
//
// The gate must run after PrepareTaskPluginSubmit (so the plugin route and any
// model folding are resolved and the body storage is final) and before
// Distribute (so a replay/conflict never spends a channel selection).
func TaskIdempotencyGate() gin.HandlerFunc {
	return func(c *gin.Context) {
		idemKey := strings.TrimSpace(c.GetHeader(IdempotencyKeyHeader))
		if idemKey == "" {
			// Opt-out: preserve the pre-patch behavior byte for byte.
			c.Next()
			return
		}

		userId := c.GetInt("id")
		digest, err := taskIdempotencyDigest(c)
		if err != nil {
			abortWithOpenAiMessage(c, http.StatusBadRequest, "Failed to read request body for idempotency", types.ErrorCodeInvalidRequest)
			return
		}

		outcome, err := service.ResolveIdempotencyGate(c.Request.Context(), userId, idemKey, digest)
		if err != nil {
			logger.LogError(c, common.LogText("task_idempotency subsystem=gate event=resolve_failed user=%d err=%s", userId, err.Error()))
			abortWithOpenAiMessage(c, http.StatusInternalServerError, "Idempotency check failed", types.ErrorCode("server_error"))
			return
		}

		switch outcome.Action {
		case service.IdempotencyActionDispatch:
			common.SetContextKey(c, constant.ContextKeyIdempotencyRecord, outcome.Record)
			common.SetContextKey(c, constant.ContextKeyIdempotencyPublicRequestID, outcome.Record.PublicRequestID)
			if outcome.RecoveryChannelId > 0 {
				common.SetContextKey(c, constant.ContextKeyIdempotencyRecoveryChannelId, outcome.RecoveryChannelId)
			}
			c.Next()
		case service.IdempotencyActionReplayTask:
			writeTaskView(c, outcome.Task)
			c.Abort()
		case service.IdempotencyActionReplayTerminal:
			writeTerminalSnapshot(c, outcome.Record)
			c.Abort()
		case service.IdempotencyActionConflict:
			abortWithOpenAiMessage(c, http.StatusConflict,
				"Idempotency-Key was already used with a different request",
				types.ErrorCode("digest_conflict"))
		case service.IdempotencyActionInFlight:
			abortWithOpenAiMessage(c, http.StatusConflict,
				"A request with this Idempotency-Key is already in flight",
				types.ErrorCode("request_in_flight"))
		default:
			abortWithOpenAiMessage(c, http.StatusInternalServerError, "Unexpected idempotency outcome", types.ErrorCode("server_error"))
		}
	}
}

// taskIdempotencyDigest computes the stable content digest for the idempotency
// record. JSON bodies digest the stored body bytes; multipart bodies digest the
// host-normalized descriptor (file bytes participate, the transient multipart
// boundary and part headers do not) so a retried multipart request replays
// instead of colliding (playbook §4.1/§5.3).
func taskIdempotencyDigest(c *gin.Context) (string, error) {
	if strings.Contains(c.GetHeader("Content-Type"), "multipart/form-data") {
		form, err := common.ParseMultipartFormReusable(c)
		if err != nil {
			return "", err
		}
		defer form.RemoveAll()
		normalized, err := service.NormalizeMultipartDescriptor(form)
		if err != nil {
			return "", err
		}
		return service.CanonicalRequestDigest(normalized), nil
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return "", err
	}
	raw, err := storage.Bytes()
	if err != nil {
		return "", err
	}
	return service.CanonicalRequestDigest(raw), nil
}

// writeTaskView renders the same task view the GET /v1/tasks/:key read route
// returns, so a replayed submission is indistinguishable from polling the
// original task.
func writeTaskView(c *gin.Context, task *model.Task) {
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

// writeTerminalSnapshot renders the terminal state of a settled record that has
// no task row (a released reservation or an adjudicated closure). It carries the
// stable public request id so key recovery and replays always resolve the same
// identifier.
func writeTerminalSnapshot(c *gin.Context, record *model.TaskIdempotencyRecord) {
	taskID := record.TaskId
	if taskID == "" {
		taskID = record.PublicRequestID
	}
	c.JSON(http.StatusOK, gin.H{
		"task_id":     taskID,
		"platform":    "",
		"status":      record.FinalStatus,
		"progress":    0,
		"fail_reason": record.FinalFailReason,
		"created_at":  record.CreatedAt,
		"finished_at": record.SettledAt,
	})
}