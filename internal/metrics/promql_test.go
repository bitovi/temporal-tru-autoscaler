package metrics

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// vectorResponse builds a PromQL /api/v1/query success response with the
// given sample values.
func vectorResponse(values ...string) string {
	samples := make([]map[string]interface{}, 0, len(values))
	for _, v := range values {
		samples = append(samples, map[string]interface{}{
			"metric": map[string]string{},
			"value":  []interface{}{1700000000.0, v},
		})
	}
	body, _ := json.Marshal(map[string]interface{}{
		"status": "success",
		"data": map[string]interface{}{
			"resultType": "vector",
			"result":     samples,
		},
	})
	return string(body)
}

func TestGetCurrentAPS_Vector(t *testing.T) {
	var gotQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		gotQuery = r.URL.Query().Get("query")
		w.Write([]byte(vectorResponse("120.5", "30")))
	}))
	defer server.Close()

	source, err := NewPromQLSource(server.URL, "", Auth{})
	if err != nil {
		t.Fatalf("NewPromQLSource: %v", err)
	}

	aps, err := source.GetCurrentAPS(context.Background(), "my-ns.a1b2c")
	if err != nil {
		t.Fatalf("GetCurrentAPS: %v", err)
	}
	if aps != 150.5 {
		t.Errorf("aps = %v, want 150.5", aps)
	}
	if !strings.Contains(gotQuery, `temporal_namespace="my-ns.a1b2c"`) {
		t.Errorf("query did not substitute namespace: %q", gotQuery)
	}
}

func TestGetCurrentAPS_EmptyVectorIsZero(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(vectorResponse()))
	}))
	defer server.Close()

	source, _ := NewPromQLSource(server.URL, "", Auth{})
	aps, err := source.GetCurrentAPS(context.Background(), "idle-ns")
	if err != nil {
		t.Fatalf("GetCurrentAPS: %v", err)
	}
	if aps != 0 {
		t.Errorf("aps = %v, want 0", aps)
	}
}

func TestGetCurrentAPS_EscapesNamespace(t *testing.T) {
	var gotQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query().Get("query")
		w.Write([]byte(vectorResponse("1")))
	}))
	defer server.Close()

	source, _ := NewPromQLSource(server.URL, "", Auth{})
	if _, err := source.GetCurrentAPS(context.Background(), `bad"ns\`); err != nil {
		t.Fatalf("GetCurrentAPS: %v", err)
	}
	if want := `temporal_namespace="bad\"ns\\"`; !strings.Contains(gotQuery, want) {
		t.Errorf("query = %q, want it to contain escaped namespace %q", gotQuery, want)
	}
}

func TestGetCurrentAPS_NaNRejected(t *testing.T) {
	// NaN compares false against every threshold, so letting it through would
	// silently freeze scaling decisions.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(vectorResponse("NaN")))
	}))
	defer server.Close()

	source, _ := NewPromQLSource(server.URL, "", Auth{})
	if _, err := source.GetCurrentAPS(context.Background(), "my-ns"); err == nil {
		t.Fatal("expected error for NaN sample value, got nil")
	}
}

func TestGetCurrentAPS_ScalarResultClearError(t *testing.T) {
	// A scalar result has a non-array "result" shape; the error must still be
	// the diagnostic one, not a JSON decode failure.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"success","data":{"resultType":"scalar","result":[1700000000,"5"]}}`))
	}))
	defer server.Close()

	source, _ := NewPromQLSource(server.URL, "", Auth{})
	_, err := source.GetCurrentAPS(context.Background(), "my-ns")
	if err == nil {
		t.Fatal("expected error for scalar result type, got nil")
	}
	if !strings.Contains(err.Error(), "instant vector") {
		t.Errorf("error = %q, want the want-an-instant-vector diagnostic", err)
	}
}

func TestNewPromQLSource_InvalidURL(t *testing.T) {
	for _, badURL := range []string{"", "prometheus.monitoring.svc:9090", "ftp://x"} {
		if _, err := NewPromQLSource(badURL, "", Auth{}); err == nil {
			t.Errorf("NewPromQLSource(%q): expected error, got nil", badURL)
		}
	}
}

func TestGetCurrentAPS_NonVectorRejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
	}))
	defer server.Close()

	source, _ := NewPromQLSource(server.URL, "", Auth{})
	if _, err := source.GetCurrentAPS(context.Background(), "my-ns"); err == nil {
		t.Fatal("expected error for matrix result type, got nil")
	}
}

func TestGetCurrentAPS_QueryError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"status":"error","errorType":"bad_data","error":"parse error"}`))
	}))
	defer server.Close()

	source, _ := NewPromQLSource(server.URL, "", Auth{})
	if _, err := source.GetCurrentAPS(context.Background(), "my-ns"); err == nil {
		t.Fatal("expected error for HTTP 400, got nil")
	}
}

func TestGetCurrentAPS_Auth(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer tok-123" {
			t.Errorf("Authorization = %q, want Bearer tok-123", got)
		}
		w.Write([]byte(vectorResponse("1")))
	}))
	defer server.Close()

	source, _ := NewPromQLSource(server.URL, "", Auth{BearerToken: "tok-123"})
	if _, err := source.GetCurrentAPS(context.Background(), "my-ns"); err != nil {
		t.Fatalf("GetCurrentAPS: %v", err)
	}
}

func TestNewPromQLSource_BadCACert(t *testing.T) {
	if _, err := NewPromQLSource("http://x", "", Auth{CACertPEM: []byte("not a cert")}); err == nil {
		t.Fatal("expected error for invalid CA cert, got nil")
	}
}

func TestDefaultQueryHasNoRate(t *testing.T) {
	// Temporal Cloud v1 metrics are pre-computed per-second rates; applying
	// rate() would be wrong. Guard against regressions in the default query.
	if strings.Contains(DefaultQuery, "rate(") {
		t.Errorf("DefaultQuery must not use rate(): %s", DefaultQuery)
	}
}
