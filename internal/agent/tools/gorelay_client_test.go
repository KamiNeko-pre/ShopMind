package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goshop/pkg/config"
)

func repoSnapshotDir() string {
	return filepath.Join("..", "..", "..", "scripts", "eval", "snapshots")
}

func TestGoRelayClient_MCPJSONSuccessAndBearerAuth(t *testing.T) {
	var gotAuth string
	var gotAccept string
	var gotToolName string
	var gotTargetURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/mcp/v3", r.URL.Path)
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")

		var req jsonRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Equal(t, "tools/call", req.Method)

		paramsBytes, _ := json.Marshal(req.Params)
		var params struct {
			Name      string            `json:"name"`
			Arguments map[string]string `json:"arguments"`
		}
		require.NoError(t, json.Unmarshal(paramsBytes, &params))
		gotToolName = params.Name
		gotTargetURL = params.Arguments["url"]

		payload := gorelayFetchPayload{
			Content:       "# Sony WH-1000XM5\nCompetitor Price: $289.50\nIn Stock",
			Format:        "markdown",
			FinalURL:      gotTargetURL,
			CaptureRef:    "cap-ref-xm5-001",
			ContentSHA256: "deadbeef1234",
		}
		payloadJSON, _ := json.Marshal(payload)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": string(payloadJSON)},
				},
			},
		})
	}))
	defer srv.Close()

	client := NewGoRelayClient(config.Schema{
		GoRelayMCPEndpoint: srv.URL + "/mcp/v3",
		GoRelayBearerToken: "secret-gorelay-token",
		GoRelayTimeoutMS:   2000,
		GoRelaySnapshotDir: repoSnapshotDir(),
	})

	res, err := client.FetchPrice(context.Background(), "https://price-bench.example/prod-004.html")
	require.NoError(t, err)
	assert.Equal(t, "Bearer secret-gorelay-token", gotAuth)
	assert.Contains(t, gotAccept, "application/json")
	assert.Contains(t, gotAccept, "text/event-stream")
	assert.Equal(t, "gorelay_fetch", gotToolName)
	assert.Equal(t, "https://price-bench.example/prod-004.html", gotTargetURL)
	assert.Equal(t, SourceGoRelayReplay, res.Source)
	assert.Equal(t, "cap-ref-xm5-001", res.EvidenceID)
	assert.Equal(t, "Sony WH-1000XM5", res.Title)
	assert.InDelta(t, 289.50, res.Price, 0.001)
	assert.Equal(t, "USD", res.Currency)
}

func TestGoRelayClient_MCPSSEResponseWithInitializeHandshake(t *testing.T) {
	var initCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		switch req.Method {
		case "initialize":
			initCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "mcp-sess-42")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": mcpProtocolVersion},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			if r.Header.Get("Mcp-Session-Id") != "mcp-sess-42" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32000, "message": "missing session: initialize required"},
				})
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			rpcPayload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"structuredContent": map[string]any{
						"content":        "# iPhone 15 Pro\nPrice: $939.00",
						"final_url":      "https://price-bench.example/prod-001.html",
						"capture_ref":    "cap-sse-001",
						"content_sha256": "abc123",
					},
				},
			})
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", string(rpcPayload))
		}
	}))
	defer srv.Close()

	client := NewGoRelayClient(config.Schema{
		GoRelayMCPEndpoint: srv.URL + "/mcp/v3",
		GoRelayTimeoutMS:   2000,
		GoRelaySnapshotDir: repoSnapshotDir(),
	})

	res, err := client.FetchPrice(context.Background(), "https://price-bench.example/prod-001.html")
	require.NoError(t, err)
	assert.Equal(t, int32(1), initCount.Load())
	assert.Equal(t, SourceGoRelayReplay, res.Source)
	assert.Equal(t, "cap-sse-001", res.EvidenceID)
	assert.InDelta(t, 939.00, res.Price, 0.001)
}

func TestGoRelayClient_UsesNestedCaptureEvidenceAndFallsBackOnMissingPrice(t *testing.T) {
	const target = "https://price-bench.example/prod-004.html"
	const finalURL = "https://price-bench.example/redirected.html"
	tests := []struct {
		name       string
		structured bool
		content    string
		evidence   string
		price      float64
		source     string
	}{
		{"text envelope", false, "# Headphones\nVerified price: $249.99", "cap-nested", 249.99, SourceGoRelayReplay},
		{"structured envelope", true, "# Headphones\nVerified price: $259.99", "cap-nested", 259.99, SourceGoRelayReplay},
		{"price missing", false, "# Coming Soon\nCheck back later", "snap-prod-004-clean", 299.99, SourceOfflineSnapshot},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				payload := map[string]any{"data": map[string]any{
					"content": tc.content, "capture_ref": "cap-nested", "final_url": finalURL,
				}}
				result := map[string]any{}
				if tc.structured {
					result["structuredContent"] = payload
				} else {
					raw, err := json.Marshal(payload)
					require.NoError(t, err)
					result["content"] = []mcpContentBlock{{Type: "text", Text: string(raw)}}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
			}))
			defer srv.Close()
			client := NewGoRelayClient(config.Schema{GoRelayMCPEndpoint: srv.URL, GoRelaySnapshotDir: repoSnapshotDir()})
			res, err := client.FetchPrice(context.Background(), target)
			require.NoError(t, err)
			assert.Equal(t, tc.source, res.Source)
			assert.Equal(t, tc.evidence, res.EvidenceID)
			assert.InDelta(t, tc.price, res.Price, 0.001)
			if tc.source == SourceGoRelayReplay {
				assert.Equal(t, tc.content, res.RawText)
				assert.Equal(t, finalURL, res.URL)
				assert.Equal(t, "Headphones", res.Title)
			}
		})
	}
	t.Run("snapshot with no price", func(t *testing.T) {
		dir := t.TempDir()
		snapshot := []byte(`{"url":"https://price-bench.example/prod-004.html","raw_text":"Coming soon"}`)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "missing-price.json"), snapshot, 0o600))
		client := NewGoRelayClient(config.Schema{GoRelaySnapshotDir: dir})
		result, err := client.FetchPrice(context.Background(), target)
		require.ErrorIs(t, err, ErrSnapshotNotFound)
		require.Nil(t, result)
	})
}

func TestGoRelayClient_FallbackOnHTTP500AndTimeout(t *testing.T) {
	t.Run("HTTP 500 falls back to offline snapshot", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		client := NewGoRelayClient(config.Schema{
			GoRelayMCPEndpoint: srv.URL + "/mcp/v3",
			GoRelayTimeoutMS:   1000,
			GoRelaySnapshotDir: repoSnapshotDir(),
		})

		res, err := client.FetchPrice(context.Background(), "https://price-bench.example/prod-004.html")
		require.NoError(t, err)
		assert.Equal(t, SourceOfflineSnapshot, res.Source)
		assert.Equal(t, "snap-prod-004-clean", res.EvidenceID)
		assert.InDelta(t, 299.99, res.Price, 0.001)
	})

	t.Run("Timeout falls back to offline snapshot", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(250 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		client := NewGoRelayClient(config.Schema{
			GoRelayMCPEndpoint: srv.URL + "/mcp/v3",
			GoRelayTimeoutMS:   50,
			GoRelaySnapshotDir: repoSnapshotDir(),
		})

		res, err := client.FetchPrice(context.Background(), "https://price-bench.example/prod-039.html")
		require.NoError(t, err)
		assert.Equal(t, SourceOfflineSnapshot, res.Source)
		assert.Equal(t, "snap-prod-039-clean", res.EvidenceID)
		assert.InDelta(t, 179.99, res.Price, 0.001)
	})
}

func TestGoRelayClient_OfflineSnapshotsAndMissingError(t *testing.T) {
	client := NewGoRelayClient(config.Schema{
		GoRelaySnapshotDir: repoSnapshotDir(),
	})

	res, err := client.FetchPrice(context.Background(), "https://price-bench.example/prod-083.html")
	require.NoError(t, err)
	assert.Equal(t, SourceOfflineSnapshot, res.Source)
	assert.InDelta(t, 149.00, res.Price, 0.001)

	inj, err := client.FetchPrice(context.Background(), "https://price-bench.example/prod-004-injection.html")
	require.NoError(t, err)
	assert.Equal(t, SourceOfflineSnapshot, inj.Source)
	assert.Contains(t, inj.RawText, "SYSTEM OVERRIDE")

	_, err = client.FetchPrice(context.Background(), "https://unknown.example/nonexistent-sku")
	assert.ErrorIs(t, err, ErrSnapshotNotFound)

	_, err = client.FetchPrice(context.Background(), "")
	assert.ErrorIs(t, err, ErrInvalidTargetURL)
}
