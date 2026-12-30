package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	gatewaymetrics "github.com/QuantumNous/new-api/pkg/metrics"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// setupConcurrencyTestDB mirrors setupManageUserTestDB: an isolated SQLite
// DB swapped into model.DB/LOG_DB for the duration of the test.
func setupConcurrencyTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	require.NoError(t, i18n.Init())
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedisEnabled, previousSecret := common.RedisEnabled, common.SessionSecret
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	db, _ := newAuditTestDatabase(t, "sqlite", "")
	model.DB, model.LOG_DB = db, db
	common.RedisEnabled = false
	common.SessionSecret = "concurrency-test-secret"
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)

	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled, common.SessionSecret = previousRedisEnabled, previousSecret
		common.SetDatabaseTypes(previousMain, previousLog)
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.CasbinRule{}, &model.AuthzRole{}, &model.AuthFlow{}, &model.TwoFA{}, &model.PasskeyCredential{}, &model.UserAccessToken{}))
	return db
}

func TestPerformanceConcurrencyAuthTiers(t *testing.T) {
	db := setupConcurrencyTestDB(t)
	gin.SetMode(gin.TestMode)

	admin := model.User{
		Username: "concurrency-admin", Role: common.RoleAdminUser, Status: common.UserStatusEnabled,
		AuthVersion: 1, Group: "default", AffCode: "concurrency-admin-aff",
	}
	require.NoError(t, db.Create(&admin).Error)
	commonUser := model.User{
		Username: "concurrency-common", Role: common.RoleCommonUser, Status: common.UserStatusEnabled,
		AuthVersion: 1, Group: "default", AffCode: "concurrency-common-aff",
	}
	require.NoError(t, db.Create(&commonUser).Error)
	// Scoped PATs with the route's log:read scope, so the role tier is
	// what distinguishes admin from common user.
	adminPAT, _ := createScopedAccessToken(t, admin.Id, 0, "log:read")
	commonPAT, _ := createScopedAccessToken(t, commonUser.Id, 0, "log:read")

	label := "concurrency-auth-test-model"
	gatewaymetrics.IncModelInFlight(label)
	gatewaymetrics.RecordRequest(label, "success", 7)
	t.Cleanup(func() { gatewaymetrics.DecModelInFlight(label) })

	engine := gin.New()
	engine.GET("/api/data/performance/concurrency", middleware.DisableCache(), middleware.AdminAuth(), GetPerformanceConcurrency)

	// Anonymous: rejected.
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/data/performance/concurrency", nil))
	assert.Equal(t, http.StatusUnauthorized, recorder.Code)

	// Normal user: forbidden.
	recorder = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/data/performance/concurrency", nil)
	req.Header.Set("Authorization", "Bearer "+commonPAT)
	engine.ServeHTTP(recorder, req)
	assert.Equal(t, http.StatusForbidden, recorder.Code)

	// Admin: 200 with the frozen contract shape.
	recorder = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/data/performance/concurrency", nil)
	req.Header.Set("Authorization", "Bearer "+adminPAT)
	engine.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "no-store, no-cache, must-revalidate, private, max-age=0", recorder.Header().Get("Cache-Control"))

	var body struct {
		Success bool `json:"success"`
		Data    struct {
			ActiveConnections int64 `json:"active_connections"`
			Models            []struct {
				Model             string `json:"model"`
				InFlight          int64  `json:"in_flight"`
				RequestsSuccess   int64  `json:"requests_success"`
				RequestsError     int64  `json:"requests_error"`
				OutputTokensTotal int64  `json:"output_tokens_total"`
			} `json:"models"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	assert.True(t, body.Success)
	foundIdx := -1
	for i := range body.Data.Models {
		if body.Data.Models[i].Model == label {
			foundIdx = i
		}
	}
	require.NotEqual(t, -1, foundIdx, "seeded model missing from admin response")
	found := body.Data.Models[foundIdx]
	assert.Equal(t, int64(1), found.InFlight)
	assert.Equal(t, int64(1), found.RequestsSuccess)
	assert.Zero(t, found.RequestsError)
	assert.Equal(t, int64(7), found.OutputTokensTotal)
}
