package metrics

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// uniqueLabel gives each test its own label so the package-global counters
// do not leak state between tests.
func uniqueLabel(t *testing.T, prefix string) string {
	t.Helper()
	return fmt.Sprintf("%s-%s", prefix, strings.ReplaceAll(t.Name(), "/", "_"))
}

// scrape renders the registry through the production handler.
func scrape(t *testing.T) string {
	t.Helper()
	recorder := httptest.NewRecorder()
	Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	return recorder.Body.String()
}

func TestLabelFor(t *testing.T) {
	long := strings.Repeat("a", 257)
	maxLen := strings.Repeat("a", 256)
	for _, tc := range []struct {
		name     string
		raw      string
		resolved bool
		want     string
	}{
		{"resolved valid", "gpt-4o", true, "gpt-4o"},
		{"resolved max length", maxLen, true, maxLen},
		{"unresolved", "gpt-4o", false, Unresolved},
		{"empty", "", true, Unresolved},
		{"too long", long, true, Unresolved},
		{"newline", "gpt\n-4o", true, Unresolved},
		{"carriage return", "gpt\r-4o", true, Unresolved},
		{"tab", "gpt\t-4o", true, Unresolved},
		{"quote", `gpt"4o`, true, Unresolved},
		{"backslash", `gpt\4o`, true, Unresolved},
		{"nul", "gpt\x004o", true, Unresolved},
		{"client garbage unresolved", "sk-SECRET-12345", false, Unresolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, LabelFor(tc.raw, tc.resolved))
		})
	}
}

func TestActiveConnectionsConcurrentExact(t *testing.T) {
	base := ActiveConnections()
	const workers, iters = 32, 200
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range iters {
				IncActiveConnections()
				DecActiveConnections()
			}
		})
	}
	wg.Wait()
	assert.Equal(t, base, ActiveConnections())
	assert.Contains(t, scrape(t), fmt.Sprintf("newapi_http_active_connections %d\n", base))
}

func TestModelInFlightConcurrentExact(t *testing.T) {
	label := uniqueLabel(t, "test-concurrent")
	const workers, iters = 16, 100
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range iters {
				IncModelInFlight(label)
				DecModelInFlight(label)
			}
		})
	}
	wg.Wait()
	assert.Contains(t, scrape(t), fmt.Sprintf("newapi_model_in_flight{model=%q} 0\n", label))
	// No residual row: a fully drained label must not appear in the snapshot.
	_, ok := findState(label)
	assert.False(t, ok)
	// Extra Dec beyond Inc must not drive the gauge negative.
	DecModelInFlight(label)
	assert.Contains(t, scrape(t), fmt.Sprintf("newapi_model_in_flight{model=%q} 0\n", label))
}

func TestRecordRequestOutcomesAndSnapshot(t *testing.T) {
	label := uniqueLabel(t, "test-record")
	RecordRequest(label, "success", 42)
	RecordRequest(label, "success", 8)
	RecordRequest(label, "error", 0)
	RecordRequest(label, "ignored", 999) // ignored outcomes are skipped
	RecordRequest(label, "", 999)
	RecordRequest(label, "ok", 999)
	RecordRequest(label, "success", -5) // non-positive tokens add no tokens

	found, ok := findState(label)
	require.True(t, ok, "recorded label missing from snapshot")
	assert.Equal(t, int64(3), found.RequestsSuccess)
	assert.Equal(t, int64(1), found.RequestsError)
	assert.Equal(t, int64(50), found.OutputTokensTotal)

	body := scrape(t)
	assert.Contains(t, body, fmt.Sprintf("newapi_relay_requests_total{model=%q,outcome=\"success\"} 3\n", label))
	assert.Contains(t, body, fmt.Sprintf("newapi_relay_requests_total{model=%q,outcome=\"error\"} 1\n", label))
	assert.Contains(t, body, fmt.Sprintf("newapi_relay_output_tokens_total{model=%q} 50\n", label))
}

func TestSnapshotSorting(t *testing.T) {
	a := uniqueLabel(t, "test-sort-a")
	b := uniqueLabel(t, "test-sort-b")
	IncModelInFlight(b)
	IncModelInFlight(b)
	IncModelInFlight(a)
	t.Cleanup(func() {
		DecModelInFlight(b)
		DecModelInFlight(b)
		DecModelInFlight(a)
	})

	snap := Snapshot()
	idx := map[string]int{}
	for i, s := range snap {
		idx[s.Model] = i
		switch s.Model {
		case a:
			assert.Equal(t, int64(1), s.InFlight)
		case b:
			assert.Equal(t, int64(2), s.InFlight)
		}
	}
	ia, okA := idx[a]
	ib, okB := idx[b]
	require.True(t, okA && okB, "sorted labels missing from snapshot")
	assert.Less(t, ib, ia, "higher in_flight must sort first")
}

func findState(model string) (ModelState, bool) {
	for _, s := range Snapshot() {
		if s.Model == model {
			return s, true
		}
	}
	return ModelState{}, false
}

func TestExpositionFormatAndContentType(t *testing.T) {
	label := uniqueLabel(t, "test-expo")
	IncModelInFlight(label)
	// CounterVec families only appear in the exposition once observed.
	RecordRequest(label, "success", 3)
	t.Cleanup(func() { DecModelInFlight(label) })

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	Handler().ServeHTTP(recorder, req)

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Header().Get("Content-Type"), "text/plain; version=0.0.4")
	body := recorder.Body.String()
	for _, want := range []string{
		"# HELP newapi_http_active_connections",
		"# TYPE newapi_http_active_connections gauge",
		"# HELP newapi_model_in_flight",
		"# TYPE newapi_model_in_flight gauge",
		"# HELP newapi_relay_requests_total",
		"# TYPE newapi_relay_requests_total counter",
		"# HELP newapi_relay_output_tokens_total",
		"# TYPE newapi_relay_output_tokens_total counter",
		fmt.Sprintf("newapi_model_in_flight{model=%q} 1", label),
	} {
		assert.Contains(t, body, want)
	}
	// Cardinality discipline: no token/user/request-string labels ever.
	for _, forbidden := range []string{`token_name`, `user_id`, `username`, `api_key`, `"sk-`} {
		assert.NotContains(t, body, forbidden)
	}
}

func TestNewServerServesOnlyMetrics(t *testing.T) {
	server := NewServer("127.0.0.1:0")
	listener, err := net.Listen("tcp", server.Addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = server.Serve(listener) }()

	resp, err := http.Get("http://" + listener.Addr().String() + "/metrics")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	resp2, err := http.Get("http://" + listener.Addr().String() + "/other")
	require.NoError(t, err)
	defer resp2.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp2.StatusCode)
}
