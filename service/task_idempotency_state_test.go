package service

import (
	"context"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// insertRecord inserts a record with a unique key and returns the persisted
// row (with ID/epoch/public id assigned by the model layer).
func insertRecord(t *testing.T, userId int, key, digest string, mutate func(*model.TaskIdempotencyRecord)) *model.TaskIdempotencyRecord {
	t.Helper()
	rec := &model.TaskIdempotencyRecord{UserId: userId, IdemKey: key, Digest: digest, State: model.TaskIdempotencyStatePending}
	if mutate != nil {
		mutate(rec)
	}
	inserted, err := model.InsertTaskIdempotencyRecord(rec)
	require.NoError(t, err)
	return inserted
}

func reloadRecord(t *testing.T, id int64) *model.TaskIdempotencyRecord {
	t.Helper()
	rec, exists, err := model.GetTaskIdempotencyById(id)
	require.NoError(t, err)
	require.True(t, exists)
	return rec
}

// makeSweepCandidate forces a record into the sweeper's candidate window:
// lease expired and idle past the TTL.
func makeSweepCandidate(t *testing.T, id int64) {
	t.Helper()
	stale := common.GetTimestamp() - 3600
	require.NoError(t, model.DB.Model(&model.TaskIdempotencyRecord{}).Where("id = ?", id).Updates(map[string]any{
		"created_at":      stale,
		"updated_at":      stale,
		"lease_expire_at": common.GetTimestamp() - 100,
	}).Error)
}

func deleteTaskPluginChannels(t *testing.T) {
	t.Helper()
	require.NoError(t, model.DB.Where("type = ?", constant.ChannelTypeTaskPlugin).Delete(&model.Channel{}).Error)
}

func createEligibleWorkerChannel(t *testing.T, name string) {
	t.Helper()
	ch := &model.Channel{Name: name, Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Key: "sk-test", Models: "worker-video", Group: "default"}
	require.NoError(t, model.DB.Create(ch).Error)
	t.Cleanup(func() { model.DB.Delete(&model.Channel{}, ch.Id) })
}

// TestIdempotencyGateTransitions walks the §5.3 rules 1-7 decision table.
func TestIdempotencyGateTransitions(t *testing.T) {
	ctx := context.Background()

	// (a) First sight of a (tenant, key): a PENDING record with a stable
	// public request id and fencing epoch 1; the caller may dispatch.
	out, err := ResolveIdempotencyGate(ctx, 1, "gate-a", "digest-a")
	require.NoError(t, err)
	require.Equal(t, IdempotencyActionDispatch, out.Action)
	require.NotNil(t, out.Record)
	assert.Equal(t, model.TaskIdempotencyStatePending, out.Record.State)
	assert.NotEmpty(t, out.Record.PublicRequestID)
	assert.Equal(t, int64(1), out.Record.FencingEpoch)

	// (b) A concurrent resubmission while the owner lease is active answers
	// 409 request_in_flight for EVERY caller, including this process (§5.3
	// rule 2) — two same-key requests must never both dispatch.
	out2, err := ResolveIdempotencyGate(ctx, 1, "gate-a", "digest-a")
	require.NoError(t, err)
	assert.Equal(t, IdempotencyActionInFlight, out2.Action)

	// (c) The same key with different content answers 409 conflict.
	out3, err := ResolveIdempotencyGate(ctx, 1, "gate-a", "digest-different")
	require.NoError(t, err)
	assert.Equal(t, IdempotencyActionConflict, out3.Action)

	// (d) Lease-expiry takeover increments the fencing epoch, and a write
	// from the previous (stale) owner is fenced out (§5.3 rule 7).
	now := common.GetTimestamp()
	staleRec := insertRecord(t, 1, "gate-takeover", "digest-t", func(r *model.TaskIdempotencyRecord) {
		r.State = model.TaskIdempotencyStatePending
		r.OwnerToken = "dead-owner"
		r.LeaseExpireAt = now - 100
		r.HeartbeatAt = now - 200
	})
	outT, err := ResolveIdempotencyGate(ctx, 1, "gate-takeover", "digest-t")
	require.NoError(t, err)
	require.Equal(t, IdempotencyActionDispatch, outT.Action)
	assert.Equal(t, int64(2), outT.Record.FencingEpoch, "takeover increments the fencing epoch")
	assert.Equal(t, IdempotencyOwnerToken, outT.Record.OwnerToken)
	// The dead owner still holds epoch 1; its next write is rejected.
	assert.ErrorIs(t, MarkIdempotencyDispatching(staleRec, 7), model.ErrIdempotencyFencingStale)

	// (e) DISPATCHED replays the original task and never creates a second.
	task := &model.Task{TaskID: "task-dispatched-1", UserId: 1, Platform: "qwen", Group: "default", Status: model.TaskStatusQueued, Quota: 100}
	require.NoError(t, model.DB.Create(task).Error)
	t.Cleanup(func() { model.DB.Delete(&model.Task{}, "task_id = ?", task.TaskID) })
	insertRecord(t, 1, "gate-dispatched", "digest-d", func(r *model.TaskIdempotencyRecord) {
		r.State = model.TaskIdempotencyStateDispatched
		r.TaskId = task.TaskID
		r.OwnerToken = IdempotencyOwnerToken
		r.LeaseExpireAt = now + 100
	})
	outD, err := ResolveIdempotencyGate(ctx, 1, "gate-dispatched", "digest-d")
	require.NoError(t, err)
	assert.Equal(t, IdempotencyActionReplayTask, outD.Action)
	require.NotNil(t, outD.Task)
	assert.Equal(t, task.TaskID, outD.Task.TaskID)

	// (f) SETTLED without a task row (a refunded disk_full failure): replay
	// the terminal snapshot; never re-dispatch, re-reserve or re-refund.
	insertRecord(t, 1, "gate-settled", "digest-s", func(r *model.TaskIdempotencyRecord) {
		r.State = model.TaskIdempotencyStateSettled
		r.FinalStatus = string(model.TaskStatusFailure)
		r.FinalFailReason = "disk_full"
		r.Refunded = true
		r.KeyClosed = true
		r.OwnerToken = IdempotencyOwnerToken
		r.LeaseExpireAt = now + 100
		r.SettledAt = now
	})
	outS, err := ResolveIdempotencyGate(ctx, 1, "gate-settled", "digest-s")
	require.NoError(t, err)
	assert.Equal(t, IdempotencyActionReplayTerminal, outS.Action)
	assert.Nil(t, outS.Task)

	// (g) A lease-expired DISPATCHING record with a persisted channel and no
	// proven rejection is result-unknown: the takeover only grants recovery on
	// the original channel (§5.3 rule 7c).
	insertRecord(t, 1, "gate-recover", "digest-r", func(r *model.TaskIdempotencyRecord) {
		r.State = model.TaskIdempotencyStateDispatching
		r.ChannelId = 5
		r.OwnerToken = "dead-owner"
		r.LeaseExpireAt = now - 100
	})
	outR, err := ResolveIdempotencyGate(ctx, 1, "gate-recover", "digest-r")
	require.NoError(t, err)
	require.Equal(t, IdempotencyActionDispatch, outR.Action)
	assert.Equal(t, 5, outR.RecoveryChannelId, "result-unknown DISPATCHING pins recovery to the original channel")

	// (h) A DISPATCHING record whose channel already has a proven deterministic
	// rejection is not result-unknown: free re-dispatch (recovery channel 0).
	insertRecord(t, 1, "gate-free", "digest-f", func(r *model.TaskIdempotencyRecord) {
		r.State = model.TaskIdempotencyStateDispatching
		r.ChannelId = 5
		r.OwnerToken = "dead-owner"
		r.LeaseExpireAt = now - 100
		r.Attempts = model.TaskIdempotencyAttempts{{ChannelId: 5, Outcome: model.TaskIdempotencyAttemptRejected, Code: "queue_full", At: now - 50}}
	})
	outF, err := ResolveIdempotencyGate(ctx, 1, "gate-free", "digest-f")
	require.NoError(t, err)
	require.Equal(t, IdempotencyActionDispatch, outF.Action)
	assert.Equal(t, 0, outF.RecoveryChannelId, "a proven rejection on the channel frees re-dispatch")
}

// TestReleasePreconditions covers the §5.3 rule 6 release gating.
func TestReleasePreconditions(t *testing.T) {
	pending := func() *model.TaskIdempotencyRecord {
		return &model.TaskIdempotencyRecord{State: model.TaskIdempotencyStatePending}
	}

	ok, reason := ReleasePreconditions(pending(), 1)
	assert.True(t, ok, reason)

	ok, reason = ReleasePreconditions(pending(), 0)
	assert.False(t, ok)
	assert.Equal(t, "no eligible candidate channel", reason)

	rec := pending()
	rec.Attempts = model.TaskIdempotencyAttempts{{Outcome: model.TaskIdempotencyAttemptAccepted}}
	ok, reason = ReleasePreconditions(rec, 1)
	assert.False(t, ok)
	assert.Equal(t, "accepted replica exists", reason)

	rec = pending()
	rec.Attempts = model.TaskIdempotencyAttempts{{Outcome: model.TaskIdempotencyAttemptUnknown}}
	ok, reason = ReleasePreconditions(rec, 1)
	assert.False(t, ok)
	assert.Equal(t, "result-unknown replica exists", reason)

	rec = pending()
	rec.Attempts = model.TaskIdempotencyAttempts{{Outcome: model.TaskIdempotencyAttemptRejected}, {Outcome: model.TaskIdempotencyAttemptRejected}}
	ok, reason = ReleasePreconditions(rec, 1)
	assert.True(t, ok, reason)

	rec = pending()
	rec.TaskId = "task-1"
	ok, reason = ReleasePreconditions(rec, 1)
	assert.False(t, ok)
	assert.Equal(t, "task row exists for the key", reason)

	rec = pending()
	rec.State = model.TaskIdempotencyStateDispatched
	ok, _ = ReleasePreconditions(rec, 1)
	assert.False(t, ok, "DISPATCHED is an accepted replica")

	rec = pending()
	rec.State = model.TaskIdempotencyStateDispatching
	rec.ChannelId = 5
	ok, reason = ReleasePreconditions(rec, 1)
	assert.False(t, ok)
	assert.Equal(t, "dispatching replica with unrecorded outcome", reason)
}

// TestAdjudicationOptions covers the §5.3 rule 8 admin rulings (i)-(iv).
func TestAdjudicationOptions(t *testing.T) {
	ctx := context.Background()

	// (i) is refused without the original channel's seal confirmation.
	recI := insertRecord(t, 1, "adj-i", "d", nil)
	assert.ErrorContains(t, AdjudicateIdempotencyRecord(ctx, recI, AdjudicationReleaseRedispatch, "", 9), "seal confirmation")

	// (i) with seal `sealed` and no task row: the reservation is released and
	// the same key may redispatch.
	recI2 := insertRecord(t, 1, "adj-i-sealed", "d", func(r *model.TaskIdempotencyRecord) {
		r.SealState = model.TaskIdempotencySealSealed
	})
	fresh := reloadRecord(t, recI2.ID)
	require.NoError(t, AdjudicateIdempotencyRecord(ctx, fresh, AdjudicationReleaseRedispatch, "", 9))
	released := reloadRecord(t, recI2.ID)
	assert.Greater(t, released.ReleasedAt, int64(0), "option (i) releases the reservation")

	// (ii) forces FAILURE, refunds nothing here (no reservation), and closes
	// the key permanently.
	recII := insertRecord(t, 1, "adj-ii", "d", nil)
	freshII := reloadRecord(t, recII.ID)
	require.NoError(t, AdjudicateIdempotencyRecord(ctx, freshII, AdjudicationForceFailure, "", 9))
	closed := reloadRecord(t, recII.ID)
	assert.True(t, closed.KeyClosed)
	assert.Equal(t, model.TaskIdempotencyStateSettled, closed.State)
	assert.Equal(t, string(model.TaskStatusFailure), closed.FinalStatus)

	// (iv) is refused while any eligible candidate channel exists.
	deleteTaskPluginChannels(t)
	createEligibleWorkerChannel(t, "adj-iv-worker")
	recIV := insertRecord(t, 1, "adj-iv", "d", func(r *model.TaskIdempotencyRecord) {
		r.Attempts = model.TaskIdempotencyAttempts{{Outcome: model.TaskIdempotencyAttemptRejected}}
	})
	freshIV := reloadRecord(t, recIV.ID)
	assert.ErrorContains(t, AdjudicateIdempotencyRecord(ctx, freshIV, AdjudicationZeroCandidate, "", 9), "zero eligible candidate channels")

	// (iii) requires verification evidence, then keeps the record in the
	// adjudication queue carrying the note.
	recIII := insertRecord(t, 1, "adj-iii", "d", nil)
	freshIII := reloadRecord(t, recIII.ID)
	assert.ErrorContains(t, AdjudicateIdempotencyRecord(ctx, freshIII, AdjudicationVerifyFirst, "", 9), "evidence")
	require.NoError(t, AdjudicateIdempotencyRecord(ctx, freshIII, AdjudicationVerifyFirst, "key query on channel 5: HTTP 404", 9))
	stamped := reloadRecord(t, recIII.ID)
	assert.True(t, stamped.AwaitingAdjudication)
	assert.Equal(t, AdjudicationVerifyFirst, stamped.Adjudication)
}

// TestForceFailRefundOnce proves the §5.4 refund-exactly-once discipline that
// the cancel endpoint and adjudication (ii)/(iv) share: the first force-fail
// refunds, and a second call on the already-terminal task never refunds again.
func TestForceFailRefundOnce(t *testing.T) {
	ctx := context.Background()
	user := &model.User{Id: 88, Username: "ff-user", AffCode: "ffa88", Quota: 0, Status: 1}
	require.NoError(t, model.DB.Create(user).Error)
	t.Cleanup(func() { model.DB.Delete(&model.User{}, user.Id) })

	task := &model.Task{TaskID: "ff-task-1", UserId: 88, Platform: "qwen", Group: "default", Quota: 500, Status: model.TaskStatusQueued}
	require.NoError(t, model.DB.Create(task).Error)
	t.Cleanup(func() { model.DB.Delete(&model.Task{}, "task_id = ?", task.TaskID) })

	fresh, exists, err := model.GetByTaskId(88, "ff-task-1")
	require.NoError(t, err)
	require.True(t, exists)
	assert.True(t, ForceFailTaskForAdjudication(ctx, fresh, "cancelled"))
	assert.Equal(t, model.TaskStatus("FAILURE"), fresh.Status)
	assert.Equal(t, 0, fresh.Quota, "the refund zeroes the task quota")

	var u model.User
	require.NoError(t, model.DB.First(&u, 88).Error)
	assert.Equal(t, 500, u.Quota, "the reservation was returned to the wallet exactly once")

	// Reload from the DB (now terminal) and force-fail again: no-op, no second
	// refund — this is the cancel-vs-poller CAS-race protection.
	fresh2, exists, err := model.GetByTaskId(88, "ff-task-1")
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, model.TaskStatus("FAILURE"), fresh2.Status)
	assert.True(t, ForceFailTaskForAdjudication(ctx, fresh2, "cancelled-again"))
	var u2 model.User
	require.NoError(t, model.DB.First(&u2, 88).Error)
	assert.Equal(t, 500, u2.Quota, "no second refund")
}

// TestSweeperReleasesAndHolds covers the §5.3 rule 6/9 PENDING_TTL sweeper:
// unaccepted idle records are released (refunding an orphaned reservation),
// while result-unknown and zero-candidate records are held and flagged for
// admin adjudication.
func TestSweeperReleasesAndHolds(t *testing.T) {
	ctx := context.Background()
	oldEnabled := constant.TaskIdempotencySweepEnabled
	constant.TaskIdempotencySweepEnabled = true
	t.Cleanup(func() { constant.TaskIdempotencySweepEnabled = oldEnabled })
	deleteTaskPluginChannels(t)

	// Case 1: an all-rejected, unreserved PENDING record with a candidate
	// channel is released.
	createEligibleWorkerChannel(t, "sweep-worker")
	rel := insertRecord(t, 1, "sweep-release", "d", func(r *model.TaskIdempotencyRecord) {
		r.Attempts = model.TaskIdempotencyAttempts{{Outcome: model.TaskIdempotencyAttemptRejected}}
	})
	makeSweepCandidate(t, rel.ID)

	// Case 2: a result-unknown record is held and flagged for adjudication.
	unk := insertRecord(t, 1, "sweep-unknown", "d", func(r *model.TaskIdempotencyRecord) {
		r.Attempts = model.TaskIdempotencyAttempts{{Outcome: model.TaskIdempotencyAttemptUnknown}}
	})
	makeSweepCandidate(t, unk.ID)

	// Case 3: an orphaned reservation is released and refunded to the wallet.
	user := &model.User{Id: 99, Username: "sweep-user", AffCode: "swa99", Quota: 0, Status: 1}
	require.NoError(t, model.DB.Create(user).Error)
	t.Cleanup(func() { model.DB.Delete(&model.User{}, user.Id) })
	ref := insertRecord(t, 99, "sweep-refund", "d", func(r *model.TaskIdempotencyRecord) {
		r.ReservedQuota = 300
		r.BillingSource = "wallet"
		r.Attempts = model.TaskIdempotencyAttempts{{Outcome: model.TaskIdempotencyAttemptRejected}}
	})
	makeSweepCandidate(t, ref.ID)

	result, err := SweepPendingIdempotencyRecords(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, result.Scanned, 3)
	assert.GreaterOrEqual(t, result.Released, 2, "the release and refund cases are released")
	assert.GreaterOrEqual(t, result.Refunded, 1, "the orphaned reservation is refunded")
	assert.GreaterOrEqual(t, result.Held, 1, "the result-unknown record is held")

	releasedRec := reloadRecord(t, rel.ID)
	assert.Greater(t, releasedRec.ReleasedAt, int64(0))
	refundedRec := reloadRecord(t, ref.ID)
	assert.Greater(t, refundedRec.ReleasedAt, int64(0))
	assert.True(t, refundedRec.Refunded)
	var u model.User
	require.NoError(t, model.DB.First(&u, 99).Error)
	assert.Equal(t, 300, u.Quota, "the orphaned reservation reached the wallet")
	unkRec := reloadRecord(t, unk.ID)
	assert.True(t, unkRec.AwaitingAdjudication, "the result-unknown record is flagged for adjudication")
	assert.Equal(t, int64(0), unkRec.ReleasedAt, "a held record is not released")

	// Case 4: with zero candidate channels, an otherwise releasable record is
	// held and flagged (§5.3 rule 9).
	model.DB.Delete(&model.Channel{}, "name = ?", "sweep-worker")
	zero := insertRecord(t, 2, "sweep-zero", "d", nil)
	makeSweepCandidate(t, zero.ID)
	_, err = SweepPendingIdempotencyRecords(ctx)
	require.NoError(t, err)
	zeroRec := reloadRecord(t, zero.ID)
	assert.True(t, zeroRec.AwaitingAdjudication, "zero-candidate records wait for adjudication")
	assert.Equal(t, int64(0), zeroRec.ReleasedAt)
}