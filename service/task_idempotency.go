package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/gin-gonic/gin"
)

// This file implements the host half of the gateway idempotent submission
// lifecycle (playbook §5.3) and the signed worker client (§4.1).
//
// State machine: PENDING(channel=null) → DISPATCHING(channel persisted) →
// DISPATCHED(task_id, billing_ref) → SETTLED. Release and key closure are
// record attributes, not states (§5.3 rules 6-9).

const (
	// WorkerSignedDigestZero is the fixed zero digest seal requests sign over
	// (§4.1 3b: seal races acceptance on the same key atomically).
	WorkerSignedDigestZero = "0000000000000000000000000000000000000000000000000000000000000000"

	// Header names of the host→worker signing contract (§4.1.1).
	HeaderJoyWorkerTenant    = "X-JoyWorker-Tenant"
	HeaderJoyWorkerRequestKey = "X-JoyWorker-Request-Key"
	HeaderJoyWorkerDigest    = "X-JoyWorker-Digest"
	HeaderJoyWorkerSignature = "X-JoyWorker-Signature"
	HeaderJoyWorkerOwner     = "X-JoyWorker-Owner"
	HeaderJoyWorkerGeneration = "X-JoyWorker-Generation"
)

var (
	// ErrIdempotencyInFlight is the §5.3 rule 2 answer for a concurrent
	// duplicate while the original dispatcher still holds a valid lease.
	ErrIdempotencyInFlight = errors.New("request_in_flight")
	// ErrIdempotencyDigestConflict is the §5.3 rule 3 answer: the same key
	// arrived with different request content.
	ErrIdempotencyDigestConflict = errors.New("idempotency_digest_conflict")
	// ErrNoEligibleChannel is the §5.3 rule 9 host-level state error: every
	// adapter channel for this key is sealed or otherwise ineligible. The
	// reservation is kept; the record stays PENDING.
	ErrNoEligibleChannel = errors.New("no_eligible_channel")
)

// IdempotencyOwnerToken identifies this host process as the dispatch owner
// of a record lease. It is per-process and stable, so lease renewal after a
// restart (new token) cannot be confused with the pre-restart owner.
var IdempotencyOwnerToken = func() string {
	token, err := common.GenerateRandomCharsKey(16)
	if err != nil || token == "" {
		token = fmt.Sprintf("%d", time.Now().UnixNano())
	}
	node := common.NodeName
	if node == "" {
		node = "node"
	}
	return node + ":" + token
}()

// ---------------------------------------------------------------------------
// Worker signing (§4.1.1)
// ---------------------------------------------------------------------------

var workerSignKeyCache struct {
	sync.Mutex
	path    string
	modTime time.Time
	key     []byte
}

// LoadWorkerSignKey reads the HMAC-SHA256 shared secret from the 0600 file
// pointed at by JOY_WORKER_SIGN_KEY_FILE. The file content is the same secret
// the worker process reads; whitespace is stripped and the key must not
// contain internal whitespace (the worker rejects such keys at startup).
// Returns nil when no key file is configured: unsigned worker calls then go
// out Bearer-only, which a signature-requiring worker rejects with 401.
func LoadWorkerSignKey() []byte {
	path := strings.TrimSpace(constant.JoyWorkerSignKeyFile)
	if path == "" {
		return nil
	}
	workerSignKeyCache.Lock()
	defer workerSignKeyCache.Unlock()
	info, err := os.Stat(path)
	if err != nil {
		logger.LogWarn(context.Background(), common.LogText("worker sign key file %s unavailable: %s", path, err.Error()))
		return nil
	}
	if workerSignKeyCache.path == path && workerSignKeyCache.modTime.Equal(info.ModTime()) && len(workerSignKeyCache.key) > 0 {
		return workerSignKeyCache.key
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		logger.LogWarn(context.Background(), common.LogText("worker sign key file %s unreadable: %s", path, err.Error()))
		return nil
	}
	key := bytes.TrimSpace(raw)
	if len(key) == 0 {
		logger.LogWarn(context.Background(), common.LogText("worker sign key file %s is empty", path))
		return nil
	}
	if bytes.ContainsAny(key, " \t\r\n") {
		logger.LogWarn(context.Background(), common.LogText("worker sign key file %s contains internal whitespace; refusing to sign", path))
		return nil
	}
	workerSignKeyCache.path = path
	workerSignKeyCache.modTime = info.ModTime()
	workerSignKeyCache.key = key
	return key
}

// SignWorkerRequest computes the hex HMAC-SHA256 over "<tenant>\n<key>\n<digest>"
// with the configured sign key. digest is the SHA256 hex of the canonical
// request content; seal requests use WorkerSignedDigestZero.
func SignWorkerRequest(tenant, key, digest string) (string, error) {
	signKey := LoadWorkerSignKey()
	if len(signKey) == 0 {
		return "", errors.New("worker sign key not configured")
	}
	mac := hmac.New(sha256.New, signKey)
	mac.Write([]byte(tenant + "\n" + key + "\n" + digest))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// WorkerSignedHeaders builds the four signing headers for one worker request.
// tenant is the new-api user id (§4.1.1 定案), key the raw Idempotency-Key
// value, digest the request content SHA256 hex (or the zero digest for seal).
func WorkerSignedHeaders(tenant, key, digest string) (map[string]string, error) {
	signature, err := SignWorkerRequest(tenant, key, digest)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		HeaderJoyWorkerTenant:    tenant,
		HeaderJoyWorkerRequestKey: key,
		HeaderJoyWorkerDigest:    digest,
		HeaderJoyWorkerSignature: signature,
	}, nil
}

// SHA256Hex returns the lowercase hex SHA256 of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ---------------------------------------------------------------------------
// Worker REST client (§4.1)
// ---------------------------------------------------------------------------

// WorkerJobResponse is the parsed body of a worker job-surface answer.
type WorkerJobResponse struct {
	StatusCode int
	// Code is the worker's machine-readable error code (queue_full,
	// capacity_pressure, sealed, digest_conflict, ...) when present.
	Code    string
	JobID   string
	Replay  bool
	Body    []byte
	Message string
}

// IsAccepted reports whether the worker accepted (or replayed) the job.
func (r *WorkerJobResponse) IsAccepted() bool {
	return r != nil && (r.StatusCode == http.StatusAccepted || r.StatusCode == http.StatusOK) && r.JobID != ""
}

// IsDeterministicRejection reports whether the worker answered with a
// rejection that provably left no job row (§5.3 rules 5-6): 429 queue_full,
// 503 capacity_pressure, 409 sealed/digest_conflict and any other answered
// 4xx. Answered 5xx and transport failures are NOT deterministic rejections —
// they leave the result unknown.
func (r *WorkerJobResponse) IsDeterministicRejection() bool {
	if r == nil {
		return false
	}
	switch {
	case r.StatusCode == http.StatusTooManyRequests,
		r.StatusCode == http.StatusServiceUnavailable,
		r.StatusCode == http.StatusConflict:
		return true
	case r.StatusCode >= 400 && r.StatusCode < 500:
		return true
	default:
		return false
	}
}

// WorkerJobClient calls the worker job surface over one channel's endpoint
// with the channel credential as Bearer and the §4.1.1 signing headers.
type WorkerJobClient struct {
	BaseURL string
	Bearer  string
	// Tenant is the new-api user id signing for (§4.1.1 定案).
	Tenant string
	// Owner/Generation are sent as X-JoyWorker-Owner/-Generation when set so
	// the worker enforces the scheduler generation check during a drain
	// handover (§10.3).
	Owner      string
	Generation string
	HTTPClient *http.Client
}

func (w *WorkerJobClient) httpClient() *http.Client {
	if w.HTTPClient != nil {
		return w.HTTPClient
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (w *WorkerJobClient) signedHeaders(key, digest string) (map[string]string, error) {
	headers, err := WorkerSignedHeaders(w.Tenant, key, digest)
	if err != nil {
		// No sign key configured: go out Bearer-only. A signature-requiring
		// worker answers 401, which the caller records as an unknown result.
		return map[string]string{}, nil
	}
	if w.Owner != "" {
		headers[HeaderJoyWorkerOwner] = w.Owner
	}
	if w.Generation != "" {
		headers[HeaderJoyWorkerGeneration] = w.Generation
	}
	return headers, nil
}

// do performs one signed worker request. digest is the SHA256 hex of the
// request body content the worker will see (canonical JSON for job create).
func (w *WorkerJobClient) do(ctx context.Context, method, path, key, digest string, body []byte, contentType string) (*WorkerJobResponse, error) {
	url := strings.TrimRight(w.BaseURL, "/") + path
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}
	if w.Bearer != "" {
		req.Header.Set("Authorization", "Bearer "+w.Bearer)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if key != "" {
		headers, herr := w.signedHeaders(key, digest)
		if herr != nil {
			return nil, herr
		}
		for name, value := range headers {
			req.Header.Set(name, value)
		}
	}
	resp, err := w.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return nil, readErr
	}
	result := &WorkerJobResponse{StatusCode: resp.StatusCode, Body: raw}
	var parsed struct {
		Code     string `json:"code"`
		Error    string `json:"error"`
		Message  string `json:"message"`
		JobID    string `json:"job_id"`
		Replayed bool   `json:"replayed"`
		Status   string `json:"status"`
	}
	if err := common.Unmarshal(raw, &parsed); err == nil {
		result.Code = parsed.Code
		if result.Code == "" {
			result.Code = parsed.Error
		}
		result.JobID = parsed.JobID
		result.Replay = parsed.Replayed
		result.Message = parsed.Message
		if result.Message == "" {
			result.Message = parsed.Error
		}
	}
	return result, nil
}

// SubmitJob posts the canonical job body to POST /job/v1/jobs (§4.1.1).
// digest must be the SHA256 hex of body (the worker compares it for
// same-key dedup).
func (w *WorkerJobClient) SubmitJob(ctx context.Context, key string, body []byte) (*WorkerJobResponse, error) {
	return w.do(ctx, http.MethodPost, "/job/v1/jobs", key, SHA256Hex(body), body, "application/json")
}

// GetJobByKey queries GET /job/v1/jobs?key=<tenant>:<key> (§4.1.2). A 404/410
// answer is the query-time result only; it never proves non-acceptance
// (§5.3 rule 5).
func (w *WorkerJobClient) GetJobByKey(ctx context.Context, key string) (*WorkerJobResponse, error) {
	return w.do(ctx, http.MethodGet, "/job/v1/jobs?key="+urlQueryEscape(w.Tenant+":"+key), "", "", nil, "")
}

// CancelJob calls the idempotent worker cancel (§4.1.3).
func (w *WorkerJobClient) CancelJob(ctx context.Context, jobID string) (*WorkerJobResponse, error) {
	return w.do(ctx, http.MethodPost, "/job/v1/jobs/"+urlQueryEscape(jobID)+"/cancel", "", WorkerSignedDigestZero, nil, "")
}

// SealKey calls POST /job/v1/jobs/seal?key=<tenant>:<key> (§4.1 3b). Seal
// signs over the fixed zero digest and races acceptance atomically on the
// worker side: accept-wins answers already_enqueued+job_id (the host stays on
// the original channel), seal-wins answers sealed (channel switch allowed).
func (w *WorkerJobClient) SealKey(ctx context.Context, key string) (*WorkerJobResponse, error) {
	return w.do(ctx, http.MethodPost, "/job/v1/jobs/seal?key="+urlQueryEscape(w.Tenant+":"+key), key, WorkerSignedDigestZero, nil, "")
}

// PutRef uploads one reference image to the worker refs store before the job
// that names it is dispatched (worker accept answers 422 missing_refs
// otherwise). The URL rule follows the channel BaseURL (RefsPathForChannel).
// A 200/201 answer (already present or newly stored) is success.
func (w *WorkerJobClient) PutRef(ctx context.Context, sha, contentType string, data []byte) (*WorkerJobResponse, error) {
	return w.do(ctx, http.MethodPut, RefsPathForChannel(w.BaseURL, sha), "", "", data, contentType)
}

// RefsPathForChannel resolves the refs upload path for a channel BaseURL.
// Rule (a), verified against the worker sources (qwen_agent.py / h3_agent.py
// register HEAD+PUT {prefix}/refs/{sha} under /agent/v1, Bearer-only auth):
// a BaseURL already ending in /agent/v1 gets /refs/{sha} appended, anything
// else gets /agent/v1/refs/{sha}. NEWAPI_REFS_PATH_TEMPLATE overrides the
// whole path ({sha} placeholder) for deployments whose ingress rewrites the
// prefix. Exported for the dispatch path and tests.
func RefsPathForChannel(baseURL, sha string) string {
	if template := strings.TrimSpace(common.GetEnvOrDefaultString("NEWAPI_REFS_PATH_TEMPLATE", "")); template != "" {
		return strings.ReplaceAll(template, "{sha}", sha)
	}
	base := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(base, "/agent/v1") {
		return "/refs/" + sha
	}
	return "/agent/v1/refs/" + sha
}

// RefsURLForChannel resolves the full refs upload URL for a channel
// BaseURL. Exported for the dispatch path and tests.
func RefsURLForChannel(baseURL, sha string) string {
	return strings.TrimRight(baseURL, "/") + RefsPathForChannel(baseURL, sha)
}

func urlQueryEscape(value string) string {
	// Minimal escaping: tenant and key are url-safe by contract; job ids are
	// host-generated. Escape the few characters that would break the query.
	replacer := strings.NewReplacer(":", "%3A", "?", "%3F", "#", "%23", "&", "%26", " ", "%20")
	return replacer.Replace(value)
}

// ---------------------------------------------------------------------------
// Idempotency gate (§5.3 rules 1-7)
// ---------------------------------------------------------------------------

// IdempotencyGateOutcome is what the submit path learned from the gate.
type IdempotencyGateOutcome struct {
	// Record is the live record when the caller may dispatch (fresh insert
	// or lease takeover). nil with Action=Replay/Conflict/InFlight means the
	// caller must not dispatch.
	Record *model.TaskIdempotencyRecord
	// Action distinguishes the outcomes for the HTTP layer.
	Action string // "dispatch" | "replay_task" | "replay_terminal" | "conflict" | "in_flight"
	// Task is the already-persisted task for replay_task.
	Task *model.Task
	// LeaseExpireAt is the new lease deadline when Action=dispatch.
	LeaseExpireAt int64
	// RecoveryChannelId pins a §5.3 rule 7c takeover dispatch to the
	// record's persisted original channel: a DISPATCHING record whose
	// channel has no proven deterministic rejection is result-unknown, and
	// recovery must replay on the original worker (the only one that dedups
	// the key). 0 means free dispatch.
	RecoveryChannelId int
}

const (
	IdempotencyActionDispatch        = "dispatch"
	IdempotencyActionReplayTask      = "replay_task"
	IdempotencyActionReplayTerminal  = "replay_terminal"
	IdempotencyActionConflict        = "conflict"
	IdempotencyActionInFlight        = "in_flight"
)

// ResolveIdempotencyGate runs the §5.3 rules 1-7 decision for one submission:
//
//   - first sight of (tenant, key): atomic PENDING insert with a stable
//     public request id, channel=null, no accounting yet → dispatch;
//   - same key, different digest → 409 conflict;
//   - SETTLED → replay the original task / terminal snapshot (including a
//     refunded disk_full failure: no re-dispatch, no re-reserve, no
//     re-refund);
//   - DISPATCHED → return the original task (no new task, no pre-consume);
//   - PENDING/DISPATCHING with an active owner lease → 409 request_in_flight;
//   - unaccepted PENDING or lease-expired record without an active lease →
//     takeover: the fencing epoch increments and this caller becomes the
//     owner. A DISPATCHING record whose lease expired is result-unknown: the
//     takeover only grants original-channel recovery (§5.3 rule 7c) and the
//     caller must recover on the persisted channel, never release.
func ResolveIdempotencyGate(ctx context.Context, userId int, idemKey, digest string) (*IdempotencyGateOutcome, error) {
	if userId <= 0 {
		return nil, errors.New("idempotency gate requires an authenticated tenant")
	}
	if idemKey == "" {
		return nil, errors.New("idempotency gate requires a key")
	}
	now := common.GetTimestamp()
	leaseSeconds := constant.TaskIdempotencyLeaseSeconds
	if leaseSeconds <= 0 {
		leaseSeconds = 120
	}
	leaseExpireAt := now + int64(leaseSeconds)

	record, err := model.InsertTaskIdempotencyRecord(&model.TaskIdempotencyRecord{
		UserId:      userId,
		IdemKey:     idemKey,
		Digest:      digest,
		State:       model.TaskIdempotencyStatePending,
		OwnerToken:  IdempotencyOwnerToken,
		LeaseExpireAt: leaseExpireAt,
		HeartbeatAt: now,
	})
	if err == nil {
		return &IdempotencyGateOutcome{
			Record:        record,
			Action:        IdempotencyActionDispatch,
			LeaseExpireAt: leaseExpireAt,
		}, nil
	}
	if !errors.Is(err, model.ErrIdempotencyKeyExists) {
		return nil, err
	}

	// Existing record: the insert raced or this key was seen before.
	if record.Digest != digest {
		return &IdempotencyGateOutcome{Record: record, Action: IdempotencyActionConflict}, nil
	}
	switch record.State {
	case model.TaskIdempotencyStateSettled:
		if record.TaskId != "" {
			task, exists, taskErr := model.GetByTaskId(userId, record.TaskId)
			if taskErr != nil {
				return nil, taskErr
			}
			if exists {
				return &IdempotencyGateOutcome{Record: record, Action: IdempotencyActionReplayTask, Task: task}, nil
			}
		}
		// Terminal without a task row (adjudicated closure, released
		// reservation): replay the terminal snapshot itself.
		return &IdempotencyGateOutcome{Record: record, Action: IdempotencyActionReplayTerminal}, nil
	case model.TaskIdempotencyStateDispatched:
		task, exists, taskErr := model.GetByTaskId(userId, record.TaskId)
		if taskErr != nil {
			return nil, taskErr
		}
		if !exists {
			// DISPATCHED but the task row is gone: result unknown; do not
			// create a second task. Hold as in-flight for adjudication.
			_ = record.FlagAwaitingAdjudication()
			return &IdempotencyGateOutcome{Record: record, Action: IdempotencyActionInFlight}, nil
		}
		return &IdempotencyGateOutcome{Record: record, Action: IdempotencyActionReplayTask, Task: task}, nil
	default:
		// PENDING or DISPATCHING.
		if record.ReleasedAt > 0 && record.State == model.TaskIdempotencyStatePending {
			// §5.3 rule 6(d)/rule 2: the reservation was released; a
			// same-key request re-reserves with a fresh billing_ref. The
			// old reservation is not revived; the record keeps its history.
			reset, won, resetErr := model.ResetForResubmission(record.ID, record.FencingEpoch, IdempotencyOwnerToken, leaseExpireAt)
			if resetErr != nil {
				return nil, resetErr
			}
			if !won {
				return &IdempotencyGateOutcome{Record: record, Action: IdempotencyActionInFlight}, nil
			}
			return &IdempotencyGateOutcome{Record: reset, Action: IdempotencyActionDispatch, LeaseExpireAt: leaseExpireAt}, nil
		}
		if record.HasActiveLease(now) {
			// §5.3 rule 2: an active owner lease produces 409 for every
			// caller — including this process. Concurrent same-key requests
			// must never both dispatch; only lease expiry allows takeover.
			return &IdempotencyGateOutcome{Record: record, Action: IdempotencyActionInFlight}, nil
		}
		// No active lease (or expired): takeover. The epoch increments so
		// any write from the previous owner is rejected (§5.3 rule 7).
		taken, won, takeoverErr := model.TakeoverTaskIdempotencyRecord(record.ID, record.FencingEpoch, record.LeaseExpireAt, IdempotencyOwnerToken, leaseExpireAt)
		if takeoverErr != nil {
			return nil, takeoverErr
		}
		if !won {
			// Someone else took the lease between load and takeover.
			return &IdempotencyGateOutcome{Record: record, Action: IdempotencyActionInFlight}, nil
		}
		// §5.3 rule 7c: a DISPATCHING record whose persisted channel has no
		// proven deterministic rejection is result-unknown; the takeover
		// only grants recovery on that original channel, never free
		// re-dispatch (a different worker would not dedup the key).
		recoveryChannelId := 0
		if taken.State == model.TaskIdempotencyStateDispatching && taken.ChannelId > 0 && !channelHasProvenRejection(taken) {
			recoveryChannelId = taken.ChannelId
		}
		return &IdempotencyGateOutcome{Record: taken, Action: IdempotencyActionDispatch, LeaseExpireAt: leaseExpireAt, RecoveryChannelId: recoveryChannelId}, nil
	}
}

// channelHasProvenRejection reports whether the record holds a deterministic
// rejection attempt on its persisted channel — the only case where a
// DISPATCHING record's outcome is known (rejected, no side effects) and free
// re-dispatch stays safe (§5.3 rules 6-7).
func channelHasProvenRejection(record *model.TaskIdempotencyRecord) bool {
	for _, attempt := range record.Attempts {
		if attempt.ChannelId == record.ChannelId && attempt.Outcome == model.TaskIdempotencyAttemptRejected {
			return true
		}
	}
	return false
}

// MarkIdempotencyDispatching persists the selected channel on the record
// before any network request goes out (§5.3 rule 4) and renews the lease.
// A stale fencing token means this owner lost the record mid-flight: the
// caller must abort the submission rather than dispatch as a zombie.
func MarkIdempotencyDispatching(record *model.TaskIdempotencyRecord, channelId int) error {
	leaseSeconds := constant.TaskIdempotencyLeaseSeconds
	if leaseSeconds <= 0 {
		leaseSeconds = 120
	}
	won, err := record.MarkDispatching(record.FencingEpoch, channelId, IdempotencyOwnerToken, common.GetTimestamp()+int64(leaseSeconds))
	if err != nil {
		return err
	}
	if !won {
		return model.ErrIdempotencyFencingStale
	}
	return nil
}

// RecordIdempotencyAttempt appends one dispatch attempt outcome under the
// record's fencing token. A stale token is not fatal for accounting: the
// record has a new owner and the attempt log of the old owner is moot.
func RecordIdempotencyAttempt(record *model.TaskIdempotencyRecord, channelId int, outcome, code, message string) {
	attempt := model.TaskIdempotencyAttempt{
		ChannelId: channelId,
		Outcome:   outcome,
		Code:      code,
		Message:   message,
		At:        common.GetTimestamp(),
	}
	if _, err := record.RecordAttempt(record.FencingEpoch, attempt); err != nil && !errors.Is(err, model.ErrIdempotencyFencingStale) {
		logger.LogError(context.Background(), common.LogText("record idempotency attempt failed: %s", err.Error()))
	}
}

// MarkIdempotencyDispatched binds the persisted task and its accounting
// reference to the record (§5.3 rule 4). billingRef is the relay RequestId,
// the existing idempotent pre-consume/refund handle.
func MarkIdempotencyDispatched(record *model.TaskIdempotencyRecord, task *model.Task, billingRef, billingSource string, subscriptionId, tokenId int) error {
	won, err := record.MarkDispatched(record.FencingEpoch, task.TaskID, billingRef, task.Quota, billingSource, subscriptionId, tokenId)
	if err != nil {
		return err
	}
	if !won {
		return model.ErrIdempotencyFencingStale
	}
	return nil
}

// SettleIdempotencyRecordForTask moves the record of a terminal task to
// SETTLED with the terminal snapshot. It is called from every terminal path
// (polling completion, timeout sweep, cancel) and is a no-op when the task
// has no idempotency record. refunded reports whether the quota was already
// returned so SETTLED replays never refund twice.
func SettleIdempotencyRecordForTask(ctx context.Context, task *model.Task) {
	if task == nil {
		return
	}
	record, exists, err := model.GetTaskIdempotencyByTaskId(task.TaskID)
	if err != nil || !exists {
		return
	}
	refunded := task.Status == model.TaskStatusFailure && task.Quota == 0
	won, settleErr := record.MarkSettled(string(task.Status), task.FailReason, refunded)
	if settleErr != nil {
		logger.LogError(ctx, common.LogText("settle idempotency record for task %s failed: %s", task.TaskID, settleErr.Error()))
		return
	}
	if !won {
		// Already settled or fenced; the terminal snapshot stands.
		logger.LogDebug(ctx, "idempotency record for task %s already settled", task.TaskID)
	}
}

// ---------------------------------------------------------------------------
// Reservation release (§5.3 rules 6, 9) and the PENDING_TTL sweeper
// ---------------------------------------------------------------------------

// ReleasePreconditions reports whether the record's reservation may be
// released automatically (§5.3 rule 6 定案):
//
//   - no accepted replica for the key (no accepted attempt, task id unset,
//     state not DISPATCHED/SETTLED);
//   - every dispatch attempt deterministically rejected, or zero attempts;
//   - no result-unknown in-flight replica (no unknown attempt, and a
//     DISPATCHING record with a persisted channel is result-unknown);
//   - at least one candidate channel exists that is not sealed for this key
//     (the caller passes the count; zero candidates route to adjudication,
//     §5.3 rule 9).
func ReleasePreconditions(record *model.TaskIdempotencyRecord, eligibleChannelCount int64) (bool, string) {
	if record == nil {
		return false, "no record"
	}
	if record.State == model.TaskIdempotencyStateDispatched || record.State == model.TaskIdempotencyStateSettled {
		return false, "record already accepted or settled"
	}
	if record.TaskId != "" {
		return false, "task row exists for the key"
	}
	for _, attempt := range record.Attempts {
		switch attempt.Outcome {
		case model.TaskIdempotencyAttemptAccepted:
			return false, "accepted replica exists"
		case model.TaskIdempotencyAttemptUnknown:
			return false, "result-unknown replica exists"
		}
	}
	if record.State == model.TaskIdempotencyStateDispatching && record.ChannelId > 0 {
		// A channel was persisted for a network attempt whose outcome was
		// never recorded: result unknown until the original channel is
		// re-checked (§5.3 rule 7c: recovery right only, no release).
		return false, "dispatching replica with unrecorded outcome"
	}
	if eligibleChannelCount <= 0 {
		return false, "no eligible candidate channel"
	}
	return true, ""
}

// SweepResult summarizes one sweeper pass.
type SweepResult struct {
	Scanned  int `json:"scanned"`
	Released int `json:"released"`
	Refunded int `json:"refunded"`
	Held     int `json:"held"`
}

// SweepPendingIdempotencyRecords is the PENDING_TTL sweeper (§5.3 rule 6):
// it evaluates release preconditions on unaccepted records whose lease
// expired and which have been idle for the TTL window. The TTL only bounds
// how long the sweeper waits before evaluating; it is never by itself a
// sufficient condition for release. Records that fail a precondition are
// held: unknown-result and zero-candidate records are flagged for admin
// adjudication (§5.3 rules 8-9) instead of being released or dropped.
func SweepPendingIdempotencyRecords(ctx context.Context) (SweepResult, error) {
	result := SweepResult{}
	if !constant.TaskIdempotencySweepEnabled {
		return result, nil
	}
	ttl := constant.TaskIdempotencyPendingTTLSeconds
	if ttl <= 0 {
		ttl = 600
	}
	staleBefore := common.GetTimestamp() - int64(ttl)
	records, err := model.ListSweepCandidates(staleBefore, 200)
	if err != nil {
		return result, err
	}
	eligible, err := model.CountEligibleTaskPluginChannels()
	if err != nil {
		return result, err
	}
	for _, record := range records {
		result.Scanned++
		ok, reason := ReleasePreconditions(record, eligible)
		if !ok {
			result.Held++
			// Unknown-result and zero-candidate records wait for the admin
			// adjudication path; flag them so they are searchable there.
			if isAdjudicationBound(reason) {
				if flagErr := record.FlagAwaitingAdjudication(); flagErr != nil {
					logger.LogError(ctx, common.LogText("flag idempotency record %d for adjudication failed: %s", record.ID, flagErr.Error()))
				}
			}
			logger.LogDebug(ctx, "idempotency sweeper held record %d (key %s): %s", record.ID, record.IdemKey, reason)
			continue
		}
		refunded := false
		if record.ReservedQuota > 0 && !record.Refunded {
			if RefundIdempotencyReservation(ctx, record, "idempotency sweeper released an unaccepted reservation") {
				refunded = true
				result.Refunded++
			}
		}
		won, releaseErr := record.MarkReservationReleased(refunded)
		if releaseErr != nil {
			logger.LogError(ctx, common.LogText("release idempotency reservation for record %d failed: %s", record.ID, releaseErr.Error()))
			result.Held++
			continue
		}
		if !won {
			// The record moved on (e.g. a same-key request took it over);
			// nothing to release.
			result.Held++
			continue
		}
		result.Released++
		logger.LogInfo(ctx, common.LogText("idempotency sweeper released record %d (key %s), refunded=%v", record.ID, record.IdemKey, refunded))
	}
	return result, nil
}

func isAdjudicationBound(reason string) bool {
	switch reason {
	case "result-unknown replica exists",
		"dispatching replica with unrecorded outcome",
		"no eligible candidate channel",
		"task row exists for the key":
		return true
	default:
		return false
	}
}

// RefundIdempotencyReservation returns a reserved quota to the tenant when
// the reservation is orphaned (no task row will ever settle it). It mirrors
// RefundTaskQuota's funding path without a task: funding source, token quota
// and used-quota decrement, then the refund log. Returns whether the refund
// succeeded; on failure the quota stays reserved for manual reconciliation
// via the record's billing_ref.
func RefundIdempotencyReservation(ctx context.Context, record *model.TaskIdempotencyRecord, reason string) bool {
	quota := record.ReservedQuota
	if quota <= 0 || record.Refunded {
		return true
	}
	if record.BillingSource == "subscription" && record.SubscriptionId > 0 {
		if _, err := model.SettleUserSubscriptionDelta(record.SubscriptionId, int64(quota)); err != nil {
			logger.LogWarn(ctx, common.LogText("failed to refund the subscription funding of idempotency record %d: %s", record.ID, err.Error()))
			return false
		}
	} else if err := model.IncreaseUserQuota(record.UserId, quota, false); err != nil {
		logger.LogWarn(ctx, common.LogText("failed to refund the wallet funding of idempotency record %d: %s", record.ID, err.Error()))
		return false
	}
	if record.TokenId > 0 {
		tokenKey := resolveTokenKey(ctx, record.TokenId, record.PublicRequestID)
		if tokenKey != "" {
			if err := model.IncreaseTokenQuota(record.TokenId, tokenKey, quota); err != nil {
				logger.LogWarn(ctx, common.LogText("failed to refund the token quota of idempotency record %d: %s", record.ID, err.Error()))
			}
		}
	}
	model.UpdateUserUsedQuota(record.UserId, -quota)
	if record.ChannelId > 0 {
		model.UpdateChannelUsedQuota(record.ChannelId, -quota)
	}
	other := model.NewLogOther()
	other.SetPublic("is_task", true)
	other.SetPublic("task_id", record.PublicRequestID)
	other.SetPublic("reason", reason)
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		UserId:    record.UserId,
		LogType:   model.LogTypeRefund,
		ChannelId: record.ChannelId,
		Quota:     quota,
		TokenId:   record.TokenId,
		Other:     other,
	})
	if _, err := record.MarkRefunded(); err != nil {
		logger.LogError(ctx, common.LogText("marking idempotency record %d refunded failed: %s", record.ID, err.Error()))
	}
	return true
}

// ---------------------------------------------------------------------------
// Admin adjudication (§5.3 rule 8)
// ---------------------------------------------------------------------------

// Adjudication options, exactly the playbook's four:
const (
	AdjudicationReleaseRedispatch = "i"   // release + refund + same-key may redispatch (seal sealed only)
	AdjudicationForceFailure      = "ii"  // force FAILURE + refund, key never redispatches
	AdjudicationVerifyFirst       = "iii" // re-check the original channel, then settle per the real state
	AdjudicationZeroCandidate     = "iv"  // zero-candidate terminal: FAILURE + refund + key closed forever
)

// AdjudicateIdempotencyRecord applies one admin adjudication option to a
// result-unknown record. Adjudication only touches billing and record state;
// it never seals or unseals (§5.3 rule 8). The audit trail (who, when,
// evidence, option) is written by the caller's audit log.
//
// Evidence gating:
//   - (i) requires the original channel's seal confirmation `sealed` — the
//     only positive exclusion evidence with the atomic race + permanent
//     rejection contract. never_accepted markers and mere unreachability are
//     NOT sufficient.
//   - (ii) and (iv) need no waiting period (they never redispatch).
//   - (iii) re-verifies via the worker key query / same-key replay on the
//     original channel before settling; a 404 there proves nothing.
//   - (iv) additionally requires zero eligible candidate channels and every
//     dispatch attempt excluded (sealed or deterministically rejected).
func AdjudicateIdempotencyRecord(ctx context.Context, record *model.TaskIdempotencyRecord, option, evidence string, adminUserId int) error {
	if record == nil {
		return errors.New("no record")
	}
	switch option {
	case AdjudicationReleaseRedispatch:
		if record.SealState != model.TaskIdempotencySealSealed {
			return fmt.Errorf("option (i) requires the original channel seal confirmation `sealed`, got %q", record.SealState)
		}
		if record.TaskId != "" {
			return errors.New("option (i) rejected: an accepted replica (task row) exists for the key")
		}
		refunded := false
		if record.ReservedQuota > 0 && !record.Refunded {
			if !RefundIdempotencyReservation(ctx, record, "admin adjudication (i): released after seal confirmation") {
				return errors.New("refund failed; the reservation stays for reconciliation via billing_ref")
			}
			refunded = true
		}
		won, err := record.MarkReservationReleased(refunded)
		if err != nil {
			return err
		}
		if !won {
			return errors.New("record moved on concurrently; re-read and retry")
		}
		if _, err := record.MarkAwaitingAdjudication(option, int64(adminUserId)); err != nil {
			return err
		}
		return nil
	case AdjudicationForceFailure, AdjudicationZeroCandidate:
		// A dispatched replica with a task row is force-failed and refunded
		// through the task billing path first; the record-level refund below
		// only covers reservations without a task.
		reason := "adjudication (ii): forced failure, key closed"
		if option == AdjudicationZeroCandidate {
			eligible, err := model.CountEligibleTaskPluginChannels()
			if err != nil {
				return err
			}
			if eligible > 0 {
				return fmt.Errorf("option (iv) requires zero eligible candidate channels, got %d", eligible)
			}
			// Every dispatch attempt must be excluded: seal `sealed` excludes
			// all of them at once (late POSTs answer 409 sealed forever);
			// without a seal, every attempt must be a deterministic rejection.
			if record.SealState != model.TaskIdempotencySealSealed {
				for _, attempt := range record.Attempts {
					if attempt.Outcome != model.TaskIdempotencyAttemptRejected {
						return fmt.Errorf("option (iv) requires every dispatch attempt excluded (deterministically rejected or seal sealed), got %q", attempt.Outcome)
					}
				}
			}
			reason = "adjudication (iv): zero-candidate terminal, key closed"
		}
		if record.TaskId != "" {
			task, exists, taskErr := model.GetByTaskId(record.UserId, record.TaskId)
			if taskErr != nil {
				return taskErr
			}
			if exists && task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
				if !ForceFailTaskForAdjudication(ctx, task, reason) {
					return errors.New("force-failing the dispatched task failed; retry adjudication")
				}
			}
		}
		refunded := false
		if record.ReservedQuota > 0 && !record.Refunded && record.TaskId == "" {
			if !RefundIdempotencyReservation(ctx, record, reason) {
				return errors.New("refund failed; the reservation stays for reconciliation via billing_ref")
			}
			refunded = true
		}
		won, err := record.CloseKeyForAdjudication(reason, refunded)
		if err != nil {
			return err
		}
		if !won {
			return errors.New("record moved on concurrently; re-read and retry")
		}
		return nil
	case AdjudicationVerifyFirst:
		// (iii) is driven by the controller: it re-queries the original
		// channel (key query / same-key replay) and then settles per the
		// real terminal state. The service side only refuses to guess:
		// verification must have produced evidence.
		if strings.TrimSpace(evidence) == "" {
			return errors.New("option (iii) requires verification evidence from the original channel")
		}
		// Keep the record in the adjudication queue carrying the
		// verification note; the terminal option ((i)/(ii)/(iv)) follows
		// from the evidence.
		if _, err := record.MarkAwaitingAdjudication(option, int64(adminUserId)); err != nil {
			return err
		}
		return nil
	default:
		return fmt.Errorf("unknown adjudication option %q", option)
	}
}

// ForceFailTaskForAdjudication force-fails a non-terminal task and refunds
// its reservation once, mirroring the timeout-sweep path (§5.4: the first
// persisted terminal wins via UpdateWithStatus CAS; a CAS loss means a
// concurrent poller already settled it and no second refund happens).
func ForceFailTaskForAdjudication(ctx context.Context, task *model.Task, reason string) bool {
	if task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
		// Already terminal: nothing to force-fail and no refund to give.
		// §5.4 first-persisted-terminal-wins — a refund happens exactly once,
		// so a second call (cancel racing the poller, repeated adjudication)
		// is a no-op rather than a double refund.
		return true
	}
	oldStatus := task.Status
	task.Status = model.TaskStatusFailure
	task.FailReason = reason
	task.FinishTime = common.GetTimestamp()
	won, err := task.UpdateWithStatus(oldStatus)
	if err != nil {
		logger.LogError(ctx, common.LogText("adjudication force-fail CAS error for task %s: %v", task.TaskID, err))
		return false
	}
	if !won {
		// A concurrent terminal writer (polling completion, timeout sweep,
		// cancel) already persisted its state; first writer wins, no refund.
		logger.LogInfo(ctx, common.LogText("adjudication force-fail: task %s already transitioned, skip refund", task.TaskID))
		return true
	}
	if task.Quota != 0 {
		RefundTaskQuota(ctx, task, reason)
	}
	reportFinalTask(task)
	return true
}

// VerifyIdempotencyRecordOnChannel performs the §5.3 rule 8(iii) re-check on
// the record's original channel: a key-scoped worker query (and, when the
// record is DISPATCHING with a persisted channel, the same-key replay
// happens in the submit path instead). Returns the worker's answer so the
// caller can settle per the real state; a 404/410 proves nothing (§5.3
// rule 5) and is reported as inconclusive.
func VerifyIdempotencyRecordOnChannel(ctx context.Context, record *model.TaskIdempotencyRecord, client *WorkerJobClient) (*WorkerJobResponse, error) {
	if record == nil || client == nil {
		return nil, errors.New("record and client are required")
	}
	return client.GetJobByKey(ctx, record.IdemKey)
}

// ---------------------------------------------------------------------------
// Request digest helpers
// ---------------------------------------------------------------------------

// CanonicalRequestDigest computes the SHA256 hex digest of the request
// content for the idempotency record and the worker signing header. For
// JSON bodies this is the digest of the stored body bytes; multipart
// submissions digest the host-normalized descriptor (file bytes participate,
// transient headers do not) — the caller supplies the normalized bytes.
func CanonicalRequestDigest(body []byte) string {
	return SHA256Hex(body)
}

// MultipartFileDescriptor is one file part inside the canonical multipart
// descriptor. The file bytes participate through SHA256; the transient part
// headers (boundary, filename, part Content-Type) deliberately do not.
type MultipartFileDescriptor struct {
	Field  string `json:"field"`
	Index  int    `json:"index"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// multipartDescriptor is the deterministic byte form of a multipart task
// submission used for the §5.3 idempotency digest. Go marshals map keys in
// sorted order and the file list is sorted by (field, index), so the same
// logical request always normalizes to the same bytes regardless of the
// random multipart boundary.
type multipartDescriptor struct {
	Values map[string][]string        `json:"values"`
	Files  []MultipartFileDescriptor `json:"files"`
}

// NormalizeMultipartDescriptor builds the canonical byte form of a parsed
// multipart form. It streams each file part through SHA256 (so large uploads
// are not buffered whole) and records the declared size from the part header.
// The returned bytes are stable: identical logical submissions produce
// identical digests, which is what lets a retried multipart request replay
// instead of colliding.
func NormalizeMultipartDescriptor(form *multipart.Form) ([]byte, error) {
	if form == nil {
		return nil, errors.New("nil multipart form")
	}
	desc := multipartDescriptor{
		Values: form.Value,
		Files:  make([]MultipartFileDescriptor, 0, len(form.File)),
	}
	if desc.Values == nil {
		desc.Values = map[string][]string{}
	}
	fields := make([]string, 0, len(form.File))
	for field := range form.File {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		for index, header := range form.File[field] {
			file, err := header.Open()
			if err != nil {
				return nil, err
			}
			hash := sha256.New()
			if _, copyErr := io.Copy(hash, file); copyErr != nil {
				file.Close()
				return nil, copyErr
			}
			file.Close()
			desc.Files = append(desc.Files, MultipartFileDescriptor{
				Field:  field,
				Index:  index,
				SHA256: hex.EncodeToString(hash.Sum(nil)),
				Size:   header.Size,
			})
		}
	}
	return json.Marshal(desc)
}

// MarshalJSONBody is a small helper for building canonical worker job bodies
// (sorted keys are the worker's canonical_json convention; Go's encoding/json
// already marshals map keys in sorted order).
func MarshalJSONBody(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// ---------------------------------------------------------------------------
// Worker refs pre-upload (§4.2 refs store, parent item 2)
// ---------------------------------------------------------------------------

// maxWorkerRefBytes mirrors the worker put_ref body limit (20 MiB).
const maxWorkerRefBytes = 20 << 20

// workerRefFields are the multipart file-part fields of the gateway client
// contract that name reference imagery.
var workerRefFields = []string{"reference_image", "references", "first_frame", "last_frame", "mid_frame"}

// IsWorkerGatewayChannel reports whether a task-plugin channel is a Joy
// worker gateway channel: its plugin config declares a worker_id (§4.1).
// Only worker channels get the refs pre-upload and the §4.1.1 signing
// headers; other task-plugin channels are untouched.
func IsWorkerGatewayChannel(channel *model.Channel) bool {
	if channel == nil {
		return false
	}
	cfg := channel.GetOtherSettings().PluginConfig
	if len(cfg) == 0 {
		return false
	}
	var parsed map[string]any
	if err := json.Unmarshal(cfg, &parsed); err != nil {
		return false
	}
	workerID, ok := parsed["worker_id"].(string)
	return ok && strings.TrimSpace(workerID) != ""
}

// EnsureWorkerRefs uploads every reference file part of a multipart task
// submission to the target worker's refs store BEFORE the job that names
// them is dispatched — the worker answers 422 missing_refs otherwise. It is
// a no-op for non-worker channels and non-multipart submissions. A 200/201
// answer (already present or newly stored) is success; any 4xx/5xx or
// transport failure returns an error, and the caller must NOT submit the
// job: the record stays unaccepted (PENDING) and the submission is
// retryable. The upload is idempotent (content-addressed PUT), so retries
// and multi-attempt dispatches never double-store.
//
// Protocol-middleware submissions (e.g. openai_image /v1/images/edits) are
// decoded into a RouteRequestContext before dispatch and their request
// body is normalized, so the live Content-Type may no longer be
// multipart. When the middleware recorded file descriptors on the
// context, the original multipart bytes are still in body storage (the
// first parse saved the original Content-Type), so the parts are
// re-parsed from there and only the decoded file fields are uploaded.
func EnsureWorkerRefs(c *gin.Context, channel *model.Channel) error {
	if channel == nil {
		return nil
	}
	// A channel selected before dispatch (protocol-middleware routes run
	// Distribute first) may arrive as a partial context channel carrying
	// only Id/Type/Name — no settings, key or base URL. Worker detection
	// and the upload client both need the stored row.
	if channel.OtherSettings == "" && channel.Id > 0 {
		if full, loadErr := model.GetChannelById(channel.Id, true); loadErr == nil && full != nil {
			channel = full
		}
	}
	if !IsWorkerGatewayChannel(channel) {
		return nil
	}
	decodedFields := protocolDecodedRefFields(c)
	if !strings.Contains(c.GetHeader("Content-Type"), "multipart/form-data") && len(decodedFields) == 0 {
		return nil
	}
	form, err := common.ParseMultipartFormReusable(c)
	if err != nil {
		return err
	}
	defer form.RemoveAll()
	keys := channel.GetKeys()
	bearer := ""
	if len(keys) > 0 {
		bearer = keys[0]
	}
	client := &WorkerJobClient{BaseURL: channel.GetBaseURL(), Bearer: bearer}
	return uploadWorkerRefParts(c.Request.Context(), client, form, decodedFields)
}

// protocolDecodedRefFields returns the set of multipart file fields the
// task-plugin protocol middleware decoded for this request, or nil when
// the request did not go through protocol decoding. It reads the
// RouteRequestContext the middleware stores on the gin context (the
// ProtocolRequestContext embeds the same value when present).
func protocolDecodedRefFields(c *gin.Context) map[string]bool {
	var files []map[string]any
	if value, exists := c.Get(pluginruntime.ContextKeyRouteRequest); exists {
		if rc, ok := value.(pluginruntime.RouteRequestContext); ok {
			files = rc.Files
		}
	}
	if len(files) == 0 {
		if value, exists := c.Get(pluginruntime.ContextKeyProtocolRequest); exists {
			if pc, ok := value.(pluginruntime.ProtocolRequestContext); ok {
				files = pc.RouteRequestContext.Files
			}
		}
	}
	if len(files) == 0 {
		return nil
	}
	fields := make(map[string]bool, len(files))
	for _, file := range files {
		if field, ok := file["field"].(string); ok && field != "" {
			fields[field] = true
		}
	}
	return fields
}

// uploadWorkerRefParts PUTs each reference file part in form to the
// worker refs store, in workerRefFields order. When decodedFields is
// non-empty (protocol-decoded submission), only fields the middleware
// decoded are uploaded; otherwise every workerRefFields part is.
func uploadWorkerRefParts(ctx context.Context, client *WorkerJobClient, form *multipart.Form, decodedFields map[string]bool) error {
	for _, field := range workerRefFields {
		if len(decodedFields) > 0 && !decodedFields[field] {
			continue
		}
		for _, header := range form.File[field] {
			file, openErr := header.Open()
			if openErr != nil {
				return fmt.Errorf("refs upload %s: open part: %w", field, openErr)
			}
			data, readErr := io.ReadAll(io.LimitReader(file, maxWorkerRefBytes+1))
			file.Close()
			if readErr != nil {
				return fmt.Errorf("refs upload %s: read part: %w", field, readErr)
			}
			if int64(len(data)) > maxWorkerRefBytes {
				return fmt.Errorf("refs upload %s: part exceeds the worker 20 MiB limit", field)
			}
			contentType := header.Header.Get("Content-Type")
			if strings.TrimSpace(contentType) == "" {
				contentType = http.DetectContentType(data)
			}
			sha := SHA256Hex(data)
			resp, putErr := client.PutRef(ctx, sha, contentType, data)
			if putErr != nil {
				return fmt.Errorf("refs upload %s sha=%s: %w", field, sha, putErr)
			}
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
				return fmt.Errorf("refs upload %s sha=%s: worker answered HTTP %d (%s)", field, sha, resp.StatusCode, resp.Code)
			}
		}
	}
	return nil
}
