package channel

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDoRequestType1ConnectionRefusedIs503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// A server that is closed before the request: connection refused.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := server.URL
	server.Close()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI}}
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)

	resp, err := doRequest(c, req, info)
	require.Nil(t, resp)
	require.Error(t, err)
	var apiErr *types.NewAPIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
	assert.Equal(t, "60", recorder.Header().Get("Retry-After"))
	// The underlying transport error is intentionally masked by
	// ErrOptionWithHideErrMsg; IsUpstreamConnectionError is exercised
	// on raw errors in TestIsUpstreamConnectionErrorClassification.
}

func TestDoRequestNonType1ConnectionErrorStays500(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := server.URL
	server.Close()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAnthropic}}
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)

	_, err = doRequest(c, req, info)
	require.Error(t, err)
	var apiErr *types.NewAPIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
	assert.Empty(t, recorder.Header().Get("Retry-After"))
}

func TestIsUpstreamConnectionErrorClassification(t *testing.T) {
	assert.False(t, IsUpstreamConnectionError(nil))
	assert.False(t, IsUpstreamConnectionError(context.Canceled))
	assert.False(t, IsUpstreamConnectionError(errors.New("upstream returned 400")))
	assert.True(t, IsUpstreamConnectionError(context.DeadlineExceeded))
	assert.True(t, IsUpstreamConnectionError(errors.New("dial tcp 127.0.0.1:8000: connect: connection refused")))
	assert.True(t, IsUpstreamConnectionError(errors.New("dial tcp: lookup host: no such host")))
}
