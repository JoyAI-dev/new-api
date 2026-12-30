package service

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workerRefsRecorder is a minimal fake worker: PUT /agent/v1/refs/{sha}
// stores the bytes, POST /job/v1/jobs accepts a job. It records the
// request order so tests can prove refs go up before the job.
type workerRefsRecorder struct {
	mu        sync.Mutex
	order     []string
	putStatus int
	auths     map[string]string
	putBodies map[string][]byte
	jobs      int
}

func (r *workerRefsRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.auths == nil {
		r.auths = map[string]string{}
		r.putBodies = map[string][]byte{}
	}
	r.order = append(r.order, req.Method+" "+req.URL.Path)
	r.auths[req.Method+" "+req.URL.Path] = req.Header.Get("Authorization")
	switch {
	case req.Method == http.MethodPut && strings.HasPrefix(req.URL.Path, "/agent/v1/refs/"):
		body, _ := io.ReadAll(req.Body)
		r.putBodies[strings.TrimPrefix(req.URL.Path, "/agent/v1/refs/")] = body
		status := r.putStatus
		if status == 0 {
			status = http.StatusCreated
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"ok":true}`))
	case req.Method == http.MethodPost && req.URL.Path == "/job/v1/jobs":
		r.jobs++
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"job_id":"job-1","status":"queued"}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func workerChannel(t *testing.T, baseURL string) *model.Channel {
	t.Helper()
	ch := &model.Channel{Key: "worker-secret-key"}
	ch.BaseURL = &baseURL
	ch.SetOtherSettings(dto.ChannelOtherSettings{
		PluginConfig: json.RawMessage(`{"worker_id":"w250-0"}`),
	})
	require.True(t, IsWorkerGatewayChannel(ch))
	return ch
}

// imagesEditsContext builds a gin context for a multipart
// /v1/images/edits submission, decoded the way the protocol middleware
// does it: the body is parsed once (saving the original Content-Type in
// body storage), the RouteRequestContext with file descriptors is stored,
// and the live Content-Type is normalized away from multipart.
func imagesEditsContext(t *testing.T, fileBytes []byte, normalize bool) (*gin.Context, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	require.NoError(t, w.WriteField("model", "unlimited-svg"))
	require.NoError(t, w.WriteField("prompt", "a test image"))
	part, err := w.CreateFormFile("reference_image", "ref.png")
	require.NoError(t, err)
	_, err = part.Write(fileBytes)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(buf.Bytes()))
	req.Header.Set("Content-Type", w.FormDataContentType())
	c.Request = req

	// Middleware decode: parses the multipart body (this saves the
	// original Content-Type for ParseMultipartFormReusable) and records
	// the file descriptors.
	form, err := common.ParseMultipartFormReusable(c)
	require.NoError(t, err)
	require.Len(t, form.File["reference_image"], 1)
	_ = form.RemoveAll()
	c.Set(pluginruntime.ContextKeyRouteRequest, pluginruntime.RouteRequestContext{
		Path:   "/v1/images/edits",
		Method: http.MethodPost,
		Files: []map[string]any{
			{"ref": "reference_image#0", "field": "reference_image", "filename": "ref.png", "mimeType": "application/octet-stream", "size": int64(len(fileBytes))},
		},
	})
	if normalize {
		// The protocol bridge normalizes the request body; the live
		// header no longer says multipart.
		c.Request.Header.Set("Content-Type", "application/json")
	}
	return c, SHA256Hex(fileBytes)
}

// TestEnsureWorkerRefsProtocolDecodedUploadsBeforeJob covers the
// openai_image path: after middleware decode the header is not
// multipart, yet the reference part must still be PUT to the worker refs
// store before the job is dispatched.
func TestEnsureWorkerRefsProtocolDecodedUploadsBeforeJob(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := &workerRefsRecorder{}
	server := httptest.NewServer(recorder)
	defer server.Close()

	fileBytes := []byte("\x89PNG\r\n\x1a\nfake-reference-bytes")
	c, sha := imagesEditsContext(t, fileBytes, true)

	require.NoError(t, EnsureWorkerRefs(c, workerChannel(t, server.URL)))

	// Dispatch only after the upload succeeded — mirrors the relay loop.
	client := &WorkerJobClient{BaseURL: server.URL, Bearer: "worker-secret-key"}
	resp, err := client.SubmitJob(c.Request.Context(), "idem-1", []byte(`{"kind":"image_to_image","references":["`+sha+`"]}`))
	require.NoError(t, err)
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	assert.Equal(t, []string{"PUT /agent/v1/refs/" + sha, "POST /job/v1/jobs"}, recorder.order,
		"refs PUT must precede the job POST")
	assert.Equal(t, "Bearer worker-secret-key", recorder.auths["PUT /agent/v1/refs/"+sha])
	assert.Equal(t, fileBytes, recorder.putBodies[sha], "refs body must be the original file bytes")
}

// TestEnsureWorkerRefsProtocolUploadFailureBlocksJob: a failed refs PUT
// returns an error, and the caller (relay loop) must not dispatch the job.
func TestEnsureWorkerRefsProtocolUploadFailureBlocksJob(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := &workerRefsRecorder{putStatus: http.StatusInternalServerError}
	server := httptest.NewServer(recorder)
	defer server.Close()

	fileBytes := []byte("reference-bytes-that-fail")
	c, _ := imagesEditsContext(t, fileBytes, true)

	err := EnsureWorkerRefs(c, workerChannel(t, server.URL))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refs upload reference_image")

	// Relay loop semantics: on refs error the job is never posted.
	if err == nil {
		client := &WorkerJobClient{BaseURL: server.URL, Bearer: "worker-secret-key"}
		_, _ = client.SubmitJob(c.Request.Context(), "idem-2", []byte(`{}`))
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	assert.Equal(t, 0, recorder.jobs, "failed refs upload must not dispatch a job")
	assert.Len(t, recorder.order, 1, "only the failed PUT should have reached the worker")
}

// TestEnsureWorkerRefsDirectMultipartUnchanged: the generic /v1/tasks
// path (live multipart header, no protocol context) still uploads.
func TestEnsureWorkerRefsDirectMultipartUnchanged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := &workerRefsRecorder{}
	server := httptest.NewServer(recorder)
	defer server.Close()

	fileBytes := []byte("direct-multipart-reference")
	c, sha := imagesEditsContext(t, fileBytes, false)
	// Generic path has no protocol-decoded context.
	c.Set(pluginruntime.ContextKeyRouteRequest, pluginruntime.RouteRequestContext{})

	require.NoError(t, EnsureWorkerRefs(c, workerChannel(t, server.URL)))
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	assert.Equal(t, []string{"PUT /agent/v1/refs/" + sha}, recorder.order)
}

// TestEnsureWorkerRefsPartialContextChannel: protocol routes select the
// channel before dispatch, so EnsureWorkerRefs may receive a partial
// context channel (Id only, no settings/key/base URL). It must load the
// stored row to detect the worker channel and upload with its key.
func TestEnsureWorkerRefsPartialContextChannel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := &workerRefsRecorder{}
	server := httptest.NewServer(recorder)
	defer server.Close()

	full := workerChannel(t, server.URL)
	require.NoError(t, model.DB.Create(full).Error)

	fileBytes := []byte("partial-channel-reference")
	c, sha := imagesEditsContext(t, fileBytes, false)

	require.NoError(t, EnsureWorkerRefs(c, &model.Channel{Id: full.Id}))
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	assert.Equal(t, []string{"PUT /agent/v1/refs/" + sha}, recorder.order)
	assert.Equal(t, "Bearer worker-secret-key", recorder.auths["PUT /agent/v1/refs/"+sha])
}

// TestEnsureWorkerRefsNonWorkerAndJSONNoOp: no upload for non-worker
// channels or JSON submissions without decoded files.
func TestEnsureWorkerRefsNonWorkerAndJSONNoOp(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := &workerRefsRecorder{}
	server := httptest.NewServer(recorder)
	defer server.Close()

	c, _ := imagesEditsContext(t, []byte("x"), true)
	plain := &model.Channel{Key: "k"}
	plain.BaseURL = &server.URL
	require.NoError(t, EnsureWorkerRefs(c, plain))

	jsonCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"unlimited-svg"}`))
	req.Header.Set("Content-Type", "application/json")
	jsonCtx.Request = req
	require.NoError(t, EnsureWorkerRefs(jsonCtx, workerChannel(t, server.URL)))

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	assert.Empty(t, recorder.order)
}
