package controller

import (
	"net/http"

	gatewaymetrics "github.com/QuantumNous/new-api/pkg/metrics"

	"github.com/gin-gonic/gin"
)

// GetPerformanceConcurrency returns the live relay concurrency snapshot:
// the global in-flight HTTP count plus per-model in-flight and completion
// counters. Admin only (see router registration). The unresolved row is
// omitted when it has no non-zero value; models are sorted by in_flight
// descending, then name.
func GetPerformanceConcurrency(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"active_connections": gatewaymetrics.ActiveConnections(),
			"models":             gatewaymetrics.Snapshot(),
		},
	})
}
