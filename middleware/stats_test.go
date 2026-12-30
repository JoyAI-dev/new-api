package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/pkg/metrics"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestStatsMiddlewareIncDec(t *testing.T) {
	gin.SetMode(gin.TestMode)
	entered := make(chan struct{})
	release := make(chan struct{})
	engine := gin.New()
	engine.Use(StatsMiddleware())
	engine.GET("/block", func(c *gin.Context) {
		close(entered)
		<-release
		c.Status(http.StatusOK)
	})

	baseStats := GetStats().ActiveConnections
	baseMetrics := metrics.ActiveConnections()

	done := make(chan struct{})
	go func() {
		defer close(done)
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/block", nil))
		assert.Equal(t, http.StatusOK, recorder.Code)
	}()

	<-entered
	assert.Equal(t, baseStats+1, GetStats().ActiveConnections)
	assert.Equal(t, baseMetrics+1, metrics.ActiveConnections())

	close(release)
	<-done
	assert.Equal(t, baseStats, GetStats().ActiveConnections)
	assert.Equal(t, baseMetrics, metrics.ActiveConnections())
}

func TestStatsMiddlewarePanicDecrements(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(gin.Recovery())
	engine.Use(StatsMiddleware())
	engine.GET("/panic", func(c *gin.Context) { panic("boom") })

	baseStats := GetStats().ActiveConnections
	baseMetrics := metrics.ActiveConnections()

	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/panic", nil))
	assert.Equal(t, http.StatusInternalServerError, recorder.Code)
	assert.Equal(t, baseStats, GetStats().ActiveConnections)
	assert.Equal(t, baseMetrics, metrics.ActiveConnections())
}

func TestGetModelInFlightSnapshotDelegates(t *testing.T) {
	label := "middleware-test-snapshot"
	metrics.IncModelInFlight(label)
	t.Cleanup(func() { metrics.DecModelInFlight(label) })

	found := false
	for _, s := range GetModelInFlightSnapshot() {
		if s.Model == label {
			found = true
			assert.Equal(t, int64(1), s.InFlight)
		}
	}
	assert.True(t, found, "seeded model missing from snapshot")
}
