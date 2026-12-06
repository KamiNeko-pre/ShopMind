package tools

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"goshop/pkg/config"
)

const (
	// SourceGoRelayReplay indicates the price page was fetched live from GoRelay MCP.
	SourceGoRelayReplay = "gorelay_replay"
	// SourceOfflineSnapshot indicates the price page was loaded from local offline snapshots.
	SourceOfflineSnapshot = "offline_snapshot"

	gorelayToolName    = "gorelay_fetch"
	mcpProtocolVersion = "2024-11-05"
)

var (
	// ErrInvalidTargetURL is returned when FetchPrice is called with an empty URL.
	ErrInvalidTargetURL = errors.New("gorelay: target url is required")
	// ErrSnapshotNotFound is returned when GoRelay is unavailable/unconfigured and no offline snapshot matches.
	ErrSnapshotNotFound = errors.New("gorelay: no matching offline snapshot found")

	pricePattern = regexp.MustCompile(`(?i)(?:USD|\$|Price:\s*\$?)\s*([0-9]{1,6}(?:,[0-9]{3})*(?:\.[0-9]{1,2})?)`)
	titlePattern = regexp.MustCompile(`(?m)^#\s+(.+)$`)
)

// ExternalPriceResult holds the normalized external price comparison evidence.
type ExternalPriceResult struct {
	URL        string   `json:"url"`
	Title      string   `json:"title"`
	Price      float64  `json:"price"`
	Currency   string   `json:"currency"`
	RawText    string   `json:"raw_text"`
	EvidenceID string   `json:"evidence_id"`
	Source     string   `json:"source"`
	Warnings   []string `json:"warnings,omitempty"`
}

// ExternalPriceFetcher fetches external competitor price pages for price-match comparison.
type ExternalPriceFetcher interface {
	FetchPrice(ctx context.Context, targetURL string) (*ExternalPriceResult, error)
}

// GoRelayClient calls GoRelay Streamable HTTP MCP (/mcp/v3) and falls back to local
// offline snapshots when GoRelayMCPEndpoint is empty or the live call fails.
type GoRelayClient struct {
	cfg        config.Schema
	httpClient *http.Client
}

// NewGoRelayClient constructs a GoRelayClient with safe Table 2.5 defaults applied.
func NewGoRelayClient(cfg config.Schema, httpClient ...*http.Client) *GoRelayClient {
	normalized := config.WithAgentDefaults(&cfg)
	var client *http.Client
	if len(httpClient) > 0 && httpClient[0] != nil {
		client = httpClient[0]
	} else {
		client = &http.Client{
			Timeout: time.Duration(normalized.GoRelayTimeoutMS) * time.Millisecond,
		}
	}
	return &GoRelayClient{
		cfg:        normalized,
		httpClient: client,
	}
}

// FetchPrice fetches external price evidence via GoRelay MCP when configured, or falls
// back to GoRelaySnapshotDir offline snapshots on unconfigured/failed MCP calls.
func (c *GoRelayClient) FetchPrice(ctx context.Context, targetURL string) (*ExternalPriceResult, error) {
	targetURL = strings.TrimSpace(targetURL)
	if targetURL == "" {
		return nil, ErrInvalidTargetURL
	}

	if strings.TrimSpace(c.cfg.GoRelayMCPEndpoint) != "" {
		res, err := c.fetchViaMCP(ctx, targetURL)
		if err == nil && res != nil {
			return res, nil
		}
	}

	return c.fetchFromSnapshot(targetURL)
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpToolCallResult struct {
	Content           []mcpContentBlock `json:"content,omitempty"`
	StructuredContent json.RawMessage   `json:"structuredContent,omitempty"`
	IsError           bool              `json:"isError,omitempty"`
}

type mcpContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type gorelayFetchPayload struct {
	Content       string   `json:"content"`
	Format        string   `json:"format"`
	FinalURL      string   `json:"final_url"`
	CaptureRef    string   `json:"capture_ref"`
	ContentSHA256 string   `json:"content_sha256"`
	Warnings      []string `json:"warnings,omitempty"`
}

func (c *GoRelayClient) fetchViaMCP(ctx context.Context, targetURL string) (*ExternalPriceResult, error) {
	timeout := time.Duration(c.cfg.GoRelayTimeoutMS) * time.Millisecond
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	sessionID := ""
	resp, statusCode, err := c.postMCP(reqCtx, sessionID, jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "tools/call",
		Params: map[string]any{
			"name": gorelayToolName,
			"arguments": map[string]any{
				"url": targetURL,
			},
		},
	})

	if needsMCPInitialize(statusCode, resp, err) {
		initSessionID, initErr := c.initializeMCPSession(reqCtx)
		if initErr == nil {
			resp, statusCode, err = c.postMCP(reqCtx, initSessionID, jsonRPCRequest{
				JSONRPC: "2.0",
				ID:      2,
				Method:  "tools/call",
				Params: map[string]any{
					"name": gorelayToolName,
					"arguments": map[string]any{
						"url": targetURL,
					},
				},
			})
		}
	}

	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("gorelay mcp http status %d", statusCode)
	}
	if resp == nil {
		return nil, errors.New("gorelay mcp empty response")
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("gorelay mcp error %d: %s", resp.Error.Code, resp.Error.Message)
	}

	return parseMCPToolResult(targetURL, resp.Result)
}

func needsMCPInitialize(statusCode int, resp *jsonRPCResponse, err error) bool {
	if err == nil && statusCode >= 200 && statusCode < 300 && (resp == nil || resp.Error == nil) {
		return false
	}
	if statusCode == http.StatusBadRequest || statusCode == http.StatusNotFound {
		return true
	}
	if resp != nil && resp.Error != nil {
		msg := strings.ToLower(resp.Error.Message)
		return strings.Contains(msg, "session") || strings.Contains(msg, "initialize")
	}
	return false
}

func (c *GoRelayClient) initializeMCPSession(ctx context.Context) (string, error) {
	reqBody, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "initialize",
		Params: map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    "goshop-agent",
				"version": "1.0.0",
			},
		},
	})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.GoRelayMCPEndpoint, bytes.NewReader(reqBody))
	if err != nil {
		return "", err
	}
	c.setMCPHeaders(req, "")

	httpResp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = httpResp.Body.Close() }()
	_, _ = io.Copy(io.Discard, httpResp.Body)

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return "", fmt.Errorf("mcp initialize status %d", httpResp.StatusCode)
	}

	sessionID := strings.TrimSpace(httpResp.Header.Get("Mcp-Session-Id"))
	if sessionID != "" {
		// Best-effort initialized notification; ignore errors.
		notifBody, _ := json.Marshal(jsonRPCRequest{
			JSONRPC: "2.0",
			Method:  "notifications/initialized",
		})
		if notifReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.GoRelayMCPEndpoint, bytes.NewReader(notifBody)); reqErr == nil {
			c.setMCPHeaders(notifReq, sessionID)
			if notifResp, doErr := c.httpClient.Do(notifReq); doErr == nil {
				_, _ = io.Copy(io.Discard, notifResp.Body)
				_ = notifResp.Body.Close()
			}
		}
	}
	return sessionID, nil
}

func (c *GoRelayClient) postMCP(ctx context.Context, sessionID string, payload jsonRPCRequest) (*jsonRPCResponse, int, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.GoRelayMCPEndpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, 0, err
	}
	c.setMCPHeaders(req, sessionID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var rpcErrResp jsonRPCResponse
		_ = json.Unmarshal(rawBody, &rpcErrResp)
		return &rpcErrResp, resp.StatusCode, fmt.Errorf("http %d", resp.StatusCode)
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		rpcResp, parseErr := parseSSERPCResponse(rawBody)
		return rpcResp, resp.StatusCode, parseErr
	}

	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(rawBody, &rpcResp); err != nil {
		return nil, resp.StatusCode, err
	}
	return &rpcResp, resp.StatusCode, nil
}

func (c *GoRelayClient) setMCPHeaders(req *http.Request, sessionID string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token := strings.TrimSpace(c.cfg.GoRelayBearerToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
}

func parseSSERPCResponse(body []byte) (*jsonRPCResponse, error) {
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)

	var dataLines []string
	var lastResp *jsonRPCResponse

	flushEvent := func() {
		if len(dataLines) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if joined == "" || joined == "[DONE]" {
			return
		}
		var candidate jsonRPCResponse
		if err := json.Unmarshal([]byte(joined), &candidate); err == nil {
			if len(candidate.Result) > 0 || candidate.Error != nil {
				lastResp = &candidate
			}
		}
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			flushEvent()
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flushEvent()

	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if lastResp == nil {
		return nil, errors.New("gorelay sse response contained no json-rpc payload")
	}
	return lastResp, nil
}

func parseMCPToolResult(targetURL string, rawResult json.RawMessage) (*ExternalPriceResult, error) {
	var toolRes mcpToolCallResult
	if err := json.Unmarshal(rawResult, &toolRes); err != nil {
		return nil, err
	}
	if toolRes.IsError {
		msg := "tool returned error"
		if len(toolRes.Content) > 0 && toolRes.Content[0].Text != "" {
			msg = toolRes.Content[0].Text
		}
		return nil, errors.New(msg)
	}

	var payload gorelayFetchPayload
	if len(toolRes.StructuredContent) > 0 {
		payload, _ = decodeGoRelayFetchPayload(toolRes.StructuredContent)
	}

	if payload.Content == "" && len(toolRes.Content) > 0 {
		rawText := strings.TrimSpace(toolRes.Content[0].Text)
		if decoded, ok := decodeGoRelayFetchPayload([]byte(rawText)); ok {
			payload = decoded
		} else {
			payload.Content = rawText
		}
	}

	if strings.TrimSpace(payload.Content) == "" {
		return nil, errors.New("gorelay returned empty content")
	}

	finalURL := payload.FinalURL
	if finalURL == "" {
		finalURL = targetURL
	}

	evidenceID := payload.CaptureRef
	if evidenceID == "" {
		evidenceID = payload.ContentSHA256
	}
	if evidenceID == "" {
		evidenceID = shortContentHash(payload.Content)
	}

	price, currency := extractPrice(payload.Content)
	if price <= 0 {
		return nil, errors.New("gorelay returned no valid price")
	}
	title := extractTitle(payload.Content)

	return &ExternalPriceResult{
		URL:        finalURL,
		Title:      title,
		Price:      price,
		Currency:   currency,
		RawText:    payload.Content,
		EvidenceID: evidenceID,
		Source:     SourceGoRelayReplay,
		Warnings:   payload.Warnings,
	}, nil
}

func decodeGoRelayFetchPayload(raw []byte) (gorelayFetchPayload, bool) {
	var payload struct {
		gorelayFetchPayload
		Data *gorelayFetchPayload `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return gorelayFetchPayload{}, false
	}
	if payload.Data != nil {
		return *payload.Data, true
	}
	return payload.gorelayFetchPayload, true
}

type offlineSnapshotFile struct {
	URL        string   `json:"url"`
	ProductID  string   `json:"product_id"`
	SKUCode    string   `json:"sku_code"`
	Title      string   `json:"title"`
	Price      float64  `json:"price"`
	Currency   string   `json:"currency"`
	RawText    string   `json:"raw_text"`
	EvidenceID string   `json:"evidence_id"`
	Warnings   []string `json:"warnings,omitempty"`
}

func (c *GoRelayClient) fetchFromSnapshot(targetURL string) (*ExternalPriceResult, error) {
	dir := strings.TrimSpace(c.cfg.GoRelaySnapshotDir)
	if dir == "" {
		return nil, ErrSnapshotNotFound
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSnapshotNotFound, err)
	}

	var fileNames []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
			fileNames = append(fileNames, entry.Name())
		}
	}
	sort.Strings(fileNames)

	normalizedTarget := normalizeURL(targetURL)
	lowerTarget := strings.ToLower(targetURL)

	var fallbackMatch *ExternalPriceResult
	for _, name := range fileNames {
		raw, readErr := os.ReadFile(filepath.Join(dir, name))
		if readErr != nil {
			continue
		}
		var snap offlineSnapshotFile
		if unmarshalErr := json.Unmarshal(raw, &snap); unmarshalErr != nil {
			continue
		}

		if normalizeURL(snap.URL) == normalizedTarget {
			if match := snapshotToResult(targetURL, snap); match != nil {
				return match, nil
			}
			continue
		}
		if fallbackMatch == nil {
			if (snap.ProductID != "" && strings.Contains(lowerTarget, strings.ToLower(snap.ProductID))) ||
				(snap.SKUCode != "" && strings.Contains(lowerTarget, strings.ToLower(snap.SKUCode))) {
				fallbackMatch = snapshotToResult(targetURL, snap)
			}
		}
	}

	if fallbackMatch != nil {
		return fallbackMatch, nil
	}
	return nil, ErrSnapshotNotFound
}

func snapshotToResult(targetURL string, snap offlineSnapshotFile) *ExternalPriceResult {
	price := snap.Price
	currency := snap.Currency
	if price <= 0 && snap.RawText != "" {
		extractedPrice, extractedCur := extractPrice(snap.RawText)
		if extractedPrice > 0 {
			price = extractedPrice
		}
		if currency == "" {
			currency = extractedCur
		}
	}
	if price <= 0 {
		return nil
	}
	if currency == "" {
		currency = "USD"
	}

	title := snap.Title
	if title == "" {
		title = extractTitle(snap.RawText)
	}

	evidenceID := snap.EvidenceID
	if evidenceID == "" {
		evidenceID = "snap_" + shortContentHash(snap.RawText)
	}

	resURL := snap.URL
	if resURL == "" {
		resURL = targetURL
	}

	return &ExternalPriceResult{
		URL:        resURL,
		Title:      title,
		Price:      price,
		Currency:   currency,
		RawText:    snap.RawText,
		EvidenceID: evidenceID,
		Source:     SourceOfflineSnapshot,
		Warnings:   snap.Warnings,
	}
}

func normalizeURL(raw string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(raw)), "/")
}

func extractPrice(content string) (float64, string) {
	matches := pricePattern.FindStringSubmatch(content)
	if len(matches) < 2 {
		return 0, "USD"
	}
	clean := strings.ReplaceAll(matches[1], ",", "")
	val, err := strconv.ParseFloat(clean, 64)
	if err != nil {
		return 0, "USD"
	}
	return val, "USD"
}

func extractTitle(content string) string {
	if matches := titlePattern.FindStringSubmatch(content); len(matches) >= 2 {
		return strings.TrimSpace(matches[1])
	}
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "<!--") {
			return trimmed
		}
	}
	return ""
}

func shortContentHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:8])
}
