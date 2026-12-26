package service

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"mime/multipart"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWorkerSigningVectors pins the §4.1.1 wire format: the signature is the
// hex HMAC-SHA256 of "<tenant>\n<key>\n<digest>" under the shared sign key.
// The expected values were computed independently (python hmac/sha256) so the
// test catches any accidental change to the signed message shape.
func TestWorkerSigningVectors(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "sign.key")
	// The loader strips surrounding whitespace; a trailing newline must not
	// change the key.
	require.NoError(t, os.WriteFile(keyPath, []byte("test-sign-key-abc123\n"), 0o600))
	old := constant.JoyWorkerSignKeyFile
	constant.JoyWorkerSignKeyFile = keyPath
	t.Cleanup(func() { constant.JoyWorkerSignKeyFile = old })

	signKey := []byte("test-sign-key-abc123")
	mac := func(message string) string {
		h := hmac.New(sha256.New, signKey)
		h.Write([]byte(message))
		return hex.EncodeToString(h.Sum(nil))
	}

	// Seal signs the fixed zero digest (§4.1 3b).
	zeroDigest := strings.Repeat("0", 64)
	sealSig, err := SignWorkerRequest("42", "abc-123", zeroDigest)
	require.NoError(t, err)
	assert.Equal(t, mac("42\nabc-123\n"+zeroDigest), sealSig)
	assert.Equal(t, "4cd65c7af79ccaa598a8a9c44699c6c9e689e3ac2e802ff28b98ea7fa1502e2c", sealSig,
		"independent vector: tenant=42 key=abc-123 digest=0*64")

	// A normal request signs the request-content digest (sha256 of the empty
	// body here; only the message shape matters).
	emptySHA := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	normSig, err := SignWorkerRequest("7", "key_2", emptySHA)
	require.NoError(t, err)
	assert.Equal(t, mac("7\nkey_2\n"+emptySHA), normSig)
	assert.Equal(t, "f33e39d7baae59593928aa70b3dacedeeca497c96b19bb76ee8703d361604dbb", normSig,
		"independent vector: tenant=7 key=key_2 digest=sha256(empty)")

	// The signed header quadruple carries tenant/key/digest/signature.
	headers, err := WorkerSignedHeaders("42", "abc-123", zeroDigest)
	require.NoError(t, err)
	assert.Equal(t, "42", headers[HeaderJoyWorkerTenant])
	assert.Equal(t, "abc-123", headers[HeaderJoyWorkerRequestKey])
	assert.Equal(t, zeroDigest, headers[HeaderJoyWorkerDigest])
	assert.Equal(t, sealSig, headers[HeaderJoyWorkerSignature])

	// Without a sign key configured, signing fails. The worker client layer
	// (WorkerJobClient.signedHeaders) turns that into Bearer-only egress; a
	// signature-requiring worker then answers 401, which the caller records
	// as an unknown result. WorkerSignedHeaders itself surfaces the error.
	constant.JoyWorkerSignKeyFile = ""
	_, headersErr := WorkerSignedHeaders("42", "abc-123", zeroDigest)
	assert.Error(t, headersErr, "no sign key => signing error (client sends Bearer-only)")
}

// TestRefsPathForChannel pins the §4.2 refs URL rule (a) and the deployment
// override: a BaseURL already ending in /agent/v1 gets /refs/{sha} appended,
// anything else gets /agent/v1/refs/{sha}; NEWAPI_REFS_PATH_TEMPLATE replaces
// the whole path ({sha} placeholder).
func TestRefsPathForChannel(t *testing.T) {
	sha := strings.Repeat("ab", 32)

	t.Setenv("NEWAPI_REFS_PATH_TEMPLATE", "")
	assert.Equal(t, "/refs/"+sha, RefsPathForChannel("https://worker.example/agent/v1", sha),
		"a BaseURL ending in /agent/v1 appends /refs/{sha}")
	assert.Equal(t, "/refs/"+sha, RefsPathForChannel("https://worker.example/agent/v1/", sha),
		"a trailing slash is trimmed before the suffix check")
	assert.Equal(t, "/agent/v1/refs/"+sha, RefsPathForChannel("https://worker.example", sha),
		"any other BaseURL gets the full /agent/v1/refs/{sha}")
	assert.Equal(t, "/agent/v1/refs/"+sha, RefsPathForChannel("https://worker.example/gateway", sha))
	assert.Equal(t, "https://worker.example/agent/v1/refs/"+sha, RefsURLForChannel("https://worker.example", sha))

	t.Setenv("NEWAPI_REFS_PATH_TEMPLATE", "/ingest/blobs/{sha}")
	assert.Equal(t, "/ingest/blobs/"+sha, RefsPathForChannel("https://worker.example", sha),
		"the template overrides the whole path")
	assert.Equal(t, "/ingest/blobs/"+sha, RefsPathForChannel("https://worker.example/agent/v1", sha),
		"the template wins over rule (a)")
}

// TestIdempotencyKeyTenantIsolation: a record is only ever visible to its own
// tenant, so the key-recovery endpoint answers 404 (never "exists") for
// another user's key.
func TestIdempotencyKeyTenantIsolation(t *testing.T) {
	record, err := model.InsertTaskIdempotencyRecord(&model.TaskIdempotencyRecord{
		UserId:  101,
		IdemKey: "isolation-key-1",
		Digest:  "d",
		State:   model.TaskIdempotencyStatePending,
	})
	require.NoError(t, err)

	found, exists, err := model.GetTaskIdempotencyByKey(101, "isolation-key-1")
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, record.ID, found.ID)

	_, exists, err = model.GetTaskIdempotencyByKey(202, "isolation-key-1")
	require.NoError(t, err)
	assert.False(t, exists, "another tenant's key must not be visible")
}

// multipartBody builds a multipart body with the given boundary, carrying a
// payload field and one reference_image file part.
func multipartBody(t *testing.T, boundary, payload string, fileBytes []byte) string {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.SetBoundary(boundary)
	require.NoError(t, w.WriteField("payload", payload))
	part, err := w.CreateFormFile("reference_image", "ref.png")
	require.NoError(t, err)
	_, err = part.Write(fileBytes)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.String()
}

func multipartDigest(t *testing.T, body, boundary string) string {
	t.Helper()
	reader := multipart.NewReader(strings.NewReader(body), boundary)
	form, err := reader.ReadForm(1 << 20)
	require.NoError(t, err)
	defer form.RemoveAll()
	normalized, err := NormalizeMultipartDescriptor(form)
	require.NoError(t, err)
	return SHA256Hex(normalized)
}

// TestNormalizeMultipartDescriptorIsBoundaryStable proves the §4.1/§5.3
// property the gate relies on: two multipart bodies carrying the same payload
// and the same file bytes but different boundaries normalize to the same
// digest, so a retried multipart request replays instead of colliding. File
// bytes participate (changing one changes the digest); the transient boundary
// and part headers do not.
func TestNormalizeMultipartDescriptorIsBoundaryStable(t *testing.T) {
	payload := `{"model":"worker-video","prompt":"a cat"}`
	fileBytes := []byte("fake-png-bytes-for-ref")

	d1 := multipartDigest(t, multipartBody(t, "boundary-AAA", payload, fileBytes), "boundary-AAA")
	d2 := multipartDigest(t, multipartBody(t, "boundary-BBB", payload, fileBytes), "boundary-BBB")
	assert.Equal(t, d1, d2, "same payload+files, different boundary => same digest")

	d3 := multipartDigest(t, multipartBody(t, "boundary-AAA", payload, []byte("different-bytes")), "boundary-AAA")
	assert.NotEqual(t, d1, d3, "different file bytes => different digest")

	d4 := multipartDigest(t, multipartBody(t, "boundary-AAA", `{"model":"other","prompt":"a cat"}`, fileBytes), "boundary-AAA")
	assert.NotEqual(t, d1, d4, "different payload => different digest")
}