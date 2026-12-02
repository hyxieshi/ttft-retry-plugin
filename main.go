package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

static const cliproxy_host_api* stored_host;

static void store_host_api(const cliproxy_host_api* host) {
	stored_host = host;
}

static int call_host_api(const char* method, const uint8_t* request, size_t request_len, cliproxy_buffer* response) {
	if (stored_host == NULL || stored_host->call == NULL) {
		return 1;
	}
	return stored_host->call(stored_host->host_ctx, method, request, request_len, response);
}

static void free_host_buffer(void* ptr, size_t len) {
	if (stored_host != NULL && stored_host->free_buffer != NULL && ptr != NULL) {
		stored_host->free_buffer(ptr, len);
	}
}
*/
import "C"

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	abiVersion    uint32 = 1
	pluginID             = "ttft-retry"
	pluginVersion        = "0.2.8"

	// pluginAuthor / pluginRepository identify the release source used by
	// the plugin store installer. Keep in sync with registry.json entries.
	pluginAuthor     = "hyxieshi"
	pluginRepository = "https://github.com/hyxieshi/ttft-retry-plugin"

	methodPluginRegister     = "plugin.register"
	methodPluginReconfigure  = "plugin.reconfigure"
	methodPluginShutdown     = "plugin.shutdown"
	methodPluginQuiesce      = "plugin.quiesce"
	methodModelRoute         = "model.route"
	methodExecutorIdentifier = "executor.identifier"
	methodExecutorExecute    = "executor.execute"
	methodExecutorStream     = "executor.execute_stream"
	methodExecutorCountToken = "executor.count_tokens"
	methodExecutorHTTP       = "executor.http_request"
	methodHostStreamEmit     = "host.stream.emit"
	methodHostStreamClose    = "host.stream.close"
)

// ---------------------------------------------------------------------------
// envelopes
// ---------------------------------------------------------------------------

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

func okEnvelopeJSON(result string) []byte {
	raw, errMarshal := json.Marshal(envelope{OK: true, Result: json.RawMessage(result)})
	if errMarshal != nil {
		return errorEnvelope("plugin_error", errMarshal.Error(), 0)
	}
	return raw
}

func okEnvelopeResult(v any) []byte {
	rawResult, errMarshal := json.Marshal(v)
	if errMarshal != nil {
		return errorEnvelope("plugin_error", errMarshal.Error(), 0)
	}
	return okEnvelopeJSON(string(rawResult))
}

func errorEnvelope(code, message string, httpStatus int) []byte {
	raw, _ := json.Marshal(envelope{
		OK: false,
		Error: &envelopeError{
			Code:       code,
			Message:    message,
			HTTPStatus: httpStatus,
		},
	})
	return raw
}

// ---------------------------------------------------------------------------
// logging
// ---------------------------------------------------------------------------

var (
	logMu    sync.Mutex
	logFile  *os.File
	logPath  string
	logBytes int64
	debugOn  atomic.Bool
)

func initLogPath() {
	if logPath != "" {
		return
	}
	path := strings.TrimSpace(os.Getenv("TTFT_RETRY_PLUGIN_LOG"))
	if path == "" {
		if exe, errExe := os.Executable(); errExe == nil {
			path = filepath.Join(filepath.Dir(exe), "ttft-retry-plugin.log")
		} else {
			path = filepath.Join(os.TempDir(), "ttft-retry-plugin.log")
		}
	}
	logPath = path
}

// logMaxBytes keeps the plugin log from growing without bound inside the
// gateway directory; the previous file is kept as .log.1.
const logMaxBytes = 8 << 20

func openLogLocked() {
	file, errOpen := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if errOpen != nil {
		return
	}
	logFile = file
	logBytes = 0
	if stat, errStat := file.Stat(); errStat == nil {
		logBytes = stat.Size()
	}
}

func rotateLogLocked() {
	if logFile != nil {
		_ = logFile.Close()
		logFile = nil
	}
	_ = os.Remove(logPath + ".1")
	_ = os.Rename(logPath, logPath+".1")
	openLogLocked()
}

func logf(format string, args ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	initLogPath()
	if logFile == nil {
		openLogLocked()
		if logFile == nil {
			return
		}
	}
	line := fmt.Sprintf("%s "+format+"\n", append([]any{time.Now().Format("2006-01-02 15:04:05.000")}, args...)...)
	if logBytes+int64(len(line)) > logMaxBytes {
		rotateLogLocked()
		if logFile == nil {
			return
		}
	}
	written, _ := logFile.WriteString(line)
	logBytes += int64(written)
}

func closeLog() {
	logMu.Lock()
	defer logMu.Unlock()
	if logFile != nil {
		_ = logFile.Close()
		logFile = nil
	}
}

// ---------------------------------------------------------------------------
// configuration
// ---------------------------------------------------------------------------

// upstreamConfig describes one OpenAI-compatible chat-completions endpoint plus
// the models routed to it. Nothing provider specific is baked in: base URL,
// credentials, extra headers and model aliases all come from the operator (via
// the console page or plugins.configs.<id>).
type upstreamConfig struct {
	Name      string
	BaseURL   string
	APIKey    string
	Headers   map[string]string
	Models    map[string]string
	FirstByte time.Duration
	Insecure  bool
	// fromService marks an upstream synthesized from a gateway service pick;
	// it is never persisted back as a manual upstream.
	fromService bool
}

type pluginConfig struct {
	upstreams   []upstreamConfig
	picks       []string
	firstByte   time.Duration
	maxAttempts int
	totalBudget time.Duration
	commitAfter time.Duration
	keepAlive   time.Duration
	insecure    bool
	debug       bool
}

func defaultConfig() pluginConfig {
	return pluginConfig{
		firstByte:   20 * time.Second,
		maxAttempts: 3,
		totalBudget: 80 * time.Second,
		commitAfter: 2500 * time.Millisecond,
		keepAlive:   5 * time.Second,
	}
}

func newUpstream(name string) upstreamConfig {
	return upstreamConfig{
		Name:    name,
		Headers: map[string]string{},
		Models:  map[string]string{},
	}
}

func (u upstreamConfig) firstByteOr(fallback time.Duration) time.Duration {
	if u.FirstByte > 0 {
		return u.FirstByte
	}
	return fallback
}

func (u upstreamConfig) clone() upstreamConfig {
	copied := u
	copied.Headers = make(map[string]string, len(u.Headers))
	for key, value := range u.Headers {
		copied.Headers[key] = value
	}
	copied.Models = make(map[string]string, len(u.Models))
	for key, value := range u.Models {
		copied.Models[key] = value
	}
	return copied
}

// modelCount reports how many model aliases this upstream claims (the wildcard
// counts as one) - used for logging and the console summary.
func (u upstreamConfig) modelCount() int {
	return len(u.Models)
}

func (u upstreamConfig) label() string {
	if strings.TrimSpace(u.Name) != "" {
		return u.Name
	}
	return "default"
}

var (
	cfgMu   sync.RWMutex
	current = defaultConfig()
	// routeEnabled is false until the host enables this plugin instance. An
	// enabled=false instance must never hijack traffic away from native routes.
	routeEnabled atomic.Bool
	// lastConfigYAML keeps the fragment pushed by the host so the settings page
	// can rebuild the config.yaml defaults after a reset.
	lastConfigYAML []byte
)

// configFilePath returns the gateway config file this plugin was loaded next to.
func configFilePath() string {
	if custom := strings.TrimSpace(os.Getenv("TTFT_RETRY_CONFIG")); custom != "" {
		return custom
	}
	if wd, errWd := os.Getwd(); errWd == nil {
		candidate := filepath.Join(wd, "config.yaml")
		if _, errStat := os.Stat(candidate); errStat == nil {
			return candidate
		}
	}
	if exe, errExe := os.Executable(); errExe == nil {
		return filepath.Join(filepath.Dir(exe), "config.yaml")
	}
	return "config.yaml"
}

func snapshotConfig() pluginConfig {
	cfgMu.RLock()
	cfg := current
	cfg.upstreams = make([]upstreamConfig, 0, len(current.upstreams))
	for _, upstream := range current.upstreams {
		cfg.upstreams = append(cfg.upstreams, upstream.clone())
	}
	if current.picks != nil {
		cfg.picks = append([]string(nil), current.picks...)
	}
	cfgMu.RUnlock()
	return cfg
}

// lookupUpstream resolves which upstream (and which upstream model name) should
// serve a requested model. Exact aliases win; the explicit "*" catch-all is only
// consulted when no upstream claims the model by name.
func lookupUpstream(cfg pluginConfig, requested string) (upstreamConfig, string, bool) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if requested == "" {
		return upstreamConfig{}, "", false
	}
	for _, upstream := range cfg.upstreams {
		if mapped, ok := upstream.Models[requested]; ok && strings.TrimSpace(mapped) != "" {
			return upstream, mapped, true
		}
	}
	for _, upstream := range cfg.upstreams {
		if mapped, ok := upstream.Models["*"]; ok && strings.TrimSpace(mapped) != "" {
			return upstream, mapped, true
		}
	}
	return upstreamConfig{}, "", false
}

// routedModelCount is the total number of hijackable aliases across upstreams.
func routedModelCount(cfg pluginConfig) int {
	total := 0
	for _, upstream := range cfg.upstreams {
		total += upstream.modelCount()
	}
	return total
}

func parseDurationMS(value string, fallback time.Duration) time.Duration {
	value = strings.TrimSpace(strings.Trim(value, `"'`))
	if value == "" {
		return fallback
	}
	if ms, errParse := strconv.Atoi(value); errParse == nil {
		if ms <= 0 {
			return 0
		}
		return time.Duration(ms) * time.Millisecond
	}
	if dur, errParse := time.ParseDuration(value); errParse == nil {
		return dur
	}
	return fallback
}

func parseIntOr(value string, fallback int) int {
	value = strings.TrimSpace(strings.Trim(value, `"'`))
	if value == "" {
		return fallback
	}
	if parsed, errParse := strconv.Atoi(value); errParse == nil {
		return parsed
	}
	return fallback
}

func parseBoolOr(value string, fallback bool) bool {
	value = strings.TrimSpace(strings.Trim(value, `"'`))
	switch strings.ToLower(value) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

// applyConfigYAML parses the small host-provided YAML fragment
// (plugins.configs.<id>) with a line scanner. It understands flat "key: value"
// pairs plus two shallow nested mappings ("models:" and "headers:"), which is
// everything an operator-written bootstrap block needs. Multi-upstream setups
// are configured from the console page instead.
func applyConfigYAML(raw []byte) {
	cfgMu.Lock()
	lastConfigYAML = append([]byte(nil), raw...)
	cfgMu.Unlock()

	base := defaultConfig()

	lines := strings.Split(string(raw), "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "---" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if indent > 0 {
			// Nested keys (legacy models/headers maps) are ignored: upstreams
			// now come only from gateway-service picks.
			continue
		}
		key, value, found := strings.Cut(trimmed, ":")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if idxComment := strings.Index(value, " #"); idxComment >= 0 {
			value = strings.TrimSpace(value[:idxComment])
		}
		if styled, unquoted := unquote(value); unquoted {
			value = styled
		}

		switch key {
		case "enabled":
			routeEnabled.Store(parseBoolOr(value, true))
		case "priority":
		case "first_byte_ms", "first-byte-ms":
			base.firstByte = parseDurationMS(value, base.firstByte)
		case "total_ms", "total-ms":
			base.totalBudget = parseDurationMS(value, base.totalBudget)
		case "max_attempts", "max-attempts":
			base.maxAttempts = parseIntOr(value, base.maxAttempts)
		case "commit_after_ms", "commit-after-ms":
			base.commitAfter = parseDurationMS(value, base.commitAfter)
		case "keepalive_ms", "keepalive-ms":
			base.keepAlive = parseDurationMS(value, base.keepAlive)
		case "insecure":
			base.insecure = parseBoolOr(value, false)
		case "debug":
			base.debug = parseBoolOr(value, false)
		}
	}

	if base.maxAttempts < 1 {
		base.maxAttempts = 1
	}
	debugOn.Store(base.debug)

	cfgMu.Lock()
	current = base
	cfgMu.Unlock()

	// The settings page stores its overrides in a small JSON file; it wins over
	// plugins.configs.<id> so the operator can tune the policy without touching
	// config.yaml.
	applyUISettings()
	effective := snapshotConfig()

	logf("config applied: upstreams=%s first_byte=%s attempts=%d total=%s keepalive=%s debug=%t",
		upstreamsSummary(effective.upstreams), effective.firstByte, effective.maxAttempts, effective.totalBudget, effective.keepAlive, effective.debug)
}

// upstreamsSummary renders a one line description for the plugin log. It never
// includes base URLs or keys: the plugin must leave no credential trace on disk.
func upstreamsSummary(upstreams []upstreamConfig) string {
	if len(upstreams) == 0 {
		return "<none>"
	}
	parts := make([]string, 0, len(upstreams))
	for _, upstream := range upstreams {
		parts = append(parts, fmt.Sprintf("%s{models=%d}", upstream.label(), upstream.modelCount()))
	}
	return strings.Join(parts, " ")
}

func unquote(value string) (string, bool) {
	if len(value) >= 2 {
		if (value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'') {
			return value[1 : len(value)-1], true
		}
	}
	return value, false
}

func maskSecret(secret string) string {
	secret = strings.TrimSpace(secret)
	if len(secret) <= 8 {
		if secret == "" {
			return "<empty>"
		}
		return "***"
	}
	return secret[:6] + "..." + secret[len(secret)-4:]
}

func routeKeys(routes map[string]string) []string {
	keys := make([]string, 0, len(routes))
	for key := range routes {
		keys = append(keys, key)
	}
	return keys
}

// ---------------------------------------------------------------------------
// host RPC
// ---------------------------------------------------------------------------

var shuttingDown atomic.Bool

func callHostRaw(method string, payload []byte) ([]byte, error) {
	cMethod := C.CString(method)
	defer C.free(unsafe.Pointer(cMethod))

	var response C.cliproxy_buffer
	var request *C.uint8_t
	if len(payload) > 0 {
		request = (*C.uint8_t)(C.CBytes(payload))
		defer C.free(unsafe.Pointer(request))
	}
	rc := C.call_host_api(cMethod, request, C.size_t(len(payload)), &response)
	var out []byte
	if response.ptr != nil && response.len > 0 {
		out = C.GoBytes(response.ptr, C.int(response.len))
		C.free_host_buffer(response.ptr, response.len)
	}
	if rc != 0 {
		return out, fmt.Errorf("host call %s failed (rc=%d): %s", method, int(rc), truncate(string(out), 300))
	}
	return out, nil
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "..."
}

type streamEmitRequest struct {
	StreamID string `json:"stream_id"`
	Payload  []byte `json:"payload,omitempty"`
	Error    string `json:"error,omitempty"`
}

type streamCloseRequest struct {
	StreamID string `json:"stream_id"`
	Error    string `json:"error,omitempty"`
}

func emitChunk(streamID string, payload []byte) error {
	if shuttingDown.Load() {
		return errors.New("plugin shutting down")
	}
	if len(payload) == 0 {
		return nil
	}
	_, errCall := callHostRaw(methodHostStreamEmit, mustJSON(streamEmitRequest{StreamID: streamID, Payload: payload}))
	return errCall
}

func closeStream(streamID, errMsg string) {
	if shuttingDown.Load() {
		return
	}
	if strings.TrimSpace(streamID) == "" {
		return
	}
	_, _ = callHostRaw(methodHostStreamClose, mustJSON(streamCloseRequest{StreamID: streamID, Error: strings.TrimSpace(errMsg)}))
}

func mustJSON(v any) []byte {
	raw, errMarshal := json.Marshal(v)
	if errMarshal != nil {
		return []byte("{}")
	}
	return raw
}

// ---------------------------------------------------------------------------
// plugin lifecycle
// ---------------------------------------------------------------------------

const registerJSON = `{"schema_version":1,` +
	`"metadata":{"Name":"ttft-retry","Version":"` + pluginVersion + `","Author":"` + pluginAuthor + `",` +
	`"GitHubRepository":"` + pluginRepository + `","Logo":"","ConfigFields":[]},` +
	`"capabilities":{"model_router":true,"executor":true,"management_api":true,` +
	`"executor_model_scope":"both",` +
	`"executor_input_formats":["chat-completions"],` +
	`"executor_output_formats":["chat-completions"]}}`

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

func handleMethod(method string, request []byte) ([]byte, error) {
	if method != methodHostStreamEmit && method != methodHostStreamClose {
		logf("call %s len=%d", method, len(request))
	}
	switch method {
	case methodPluginRegister, methodPluginReconfigure:
		// The host passes plugins.configs.<id> as config_yaml for both register
		// and reconfigure, so the first load must apply it as well.
		var req lifecycleRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			logf("%s: bad lifecycle request: %v", method, errUnmarshal)
		} else {
			applyConfigYAML(req.ConfigYAML)
		}
		return okEnvelopeJSON(registerJSON), nil
	case methodPluginQuiesce:
		return okEnvelopeJSON(`{"schema_version":1}`), nil
	case methodModelRoute:
		return handleModelRoute(request)
	case methodExecutorIdentifier:
		return okEnvelopeJSON(`{"identifier":"` + pluginID + `"}`), nil
	case methodExecutorExecute:
		return handleExecutorExecute(request)
	case methodExecutorStream:
		return handleExecutorStream(request)
	case methodExecutorCountToken:
		return errorEnvelope("not_supported", "count_tokens is not implemented by "+pluginID, 501), nil
	case methodExecutorHTTP:
		return errorEnvelope("not_supported", "http_request is not implemented by "+pluginID, 501), nil
	case methodManagementRegister:
		return handleManagementRegister()
	case methodManagementHandle:
		return handleManagementHandle(request)
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method, 0), nil
	}
}

// ---------------------------------------------------------------------------
// model router
// ---------------------------------------------------------------------------

type modelRouteRequest struct {
	PluginID       string
	SourceFormat   string
	RequestedModel string
	Stream         bool
	Body           []byte
	Metadata       json.RawMessage
}

type modelRouteResponse struct {
	Handled     bool   `json:"Handled"`
	TargetKind  string `json:"TargetKind"`
	Target      string `json:"Target"`
	TargetModel string `json:"TargetModel"`
	Reason      string `json:"Reason"`
}

func handleModelRoute(request []byte) ([]byte, error) {
	var req modelRouteRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	if !routeEnabled.Load() {
		logf("model.route: plugin not enabled, pass through model=%q", req.RequestedModel)
		return okEnvelopeResult(modelRouteResponse{}), nil
	}
	cfg := snapshotConfig()
	modelName := strings.ToLower(strings.TrimSpace(req.RequestedModel))
	if modelName == "" && len(req.Body) > 0 {
		modelName = strings.ToLower(strings.TrimSpace(modelFromBody(req.Body)))
	}
	upstream, upstreamModel, ok := lookupUpstream(cfg, modelName)
	if !ok {
		return okEnvelopeResult(modelRouteResponse{}), nil
	}
	logf("model.route: hijack model=%q -> %s/%s stream=%v source_format=%s", modelName, upstream.label(), upstreamModel, req.Stream, req.SourceFormat)
	pluginMetrics.record("hijack", 0, fmt.Sprintf("model=%s upstream=%s stream=%v", modelName, upstream.label(), req.Stream))
	return okEnvelopeResult(modelRouteResponse{
		Handled:    true,
		TargetKind: "self",
		Target:     pluginID,
		Reason:     "first-byte timeout retry executor",
	}), nil
}

func modelFromBody(body []byte) string {
	var probe struct {
		Model string `json:"model"`
	}
	if errUnmarshal := json.Unmarshal(body, &probe); errUnmarshal != nil {
		return ""
	}
	return probe.Model
}

// ---------------------------------------------------------------------------
// executor
// ---------------------------------------------------------------------------

type executorRequest struct {
	AuthID          string
	AuthProvider    string
	Model           string
	Format          string
	Stream          bool
	Alt             string
	OriginalRequest []byte
	SourceFormat    string
	Payload         []byte
	StreamID        string `json:"stream_id"`
	HostCallbackID  string `json:"host_callback_id"`
}

func (r executorRequest) body() []byte {
	if len(r.Payload) > 0 {
		return r.Payload
	}
	return r.OriginalRequest
}

// reqSeq numbers upstream executions so interleaved log lines stay attributable.
var reqSeq atomic.Uint64

func handleExecutorStream(request []byte) ([]byte, error) {
	var req executorRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	streamID := strings.TrimSpace(req.StreamID)
	if streamID == "" {
		logf("execute_stream rejected: stream_id missing")
		return errorEnvelope("executor_error", "stream_id is required for executor.execute_stream", 0), nil
	}
	if shuttingDown.Load() {
		logf("execute_stream rejected: plugin is in shutting-down state")
		return errorEnvelope("executor_error", "plugin shutting down", 503), nil
	}
	rid := reqSeq.Add(1)
	logf("rid=%d stream start model=%q stream_id=%s", rid, req.Model, streamID)

	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				logf("rid=%d stream panic: %v", rid, recovered)
				closeStream(streamID, fmt.Sprintf("stream panic: %v", recovered))
			}
		}()
		if errRun := runStream(context.Background(), req, streamID, rid); errRun != nil {
			logf("rid=%d stream failed: %v", rid, errRun)
			closeStream(streamID, errRun.Error())
			return
		}
		closeStream(streamID, "")
	}()

	return okEnvelopeJSON(`{"headers":{"content-type":["text/event-stream"],"cache-control":["no-cache"]}}`), nil
}

func handleExecutorExecute(request []byte) ([]byte, error) {
	var req executorRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	payload, errRun := runNonStream(context.Background(), req)
	if errRun != nil {
		logf("execute failed: %v", errRun)
		return errorEnvelope("executor_error", errRun.Error(), statusFromError(errRun)), nil
	}
	raw, _ := json.Marshal(map[string]any{
		"Payload": payload,
		"Headers": map[string][]string{"content-type": {"application/json"}},
	})
	return okEnvelopeJSON(string(raw)), nil
}

type upstreamStatusError struct {
	status int
	body   string
}

func (e *upstreamStatusError) Error() string {
	return fmt.Sprintf("upstream status %d: %s", e.status, truncate(e.body, 400))
}

func statusFromError(err error) int {
	var statusErr *upstreamStatusError
	if errors.As(err, &statusErr) {
		return statusErr.status
	}
	return 502
}

// retryableError marks failures worth another attempt.
type retryableError struct{ err error }

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

func retryable(err error) error {
	if err == nil {
		return nil
	}
	return &retryableError{err: err}
}

func isRetryable(err error) bool {
	var target *retryableError
	return errors.As(err, &target)
}

func retryableStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	}
	return false
}

func firstByteTimeoutError(wait time.Duration) error {
	return fmt.Errorf("no first byte within %s", wait)
}

func newHTTPClient(insecure bool) *http.Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	// No client-level Timeout on purpose: generations may legitimately stream
	// for minutes. The first-byte deadline is enforced per attempt below.
	return &http.Client{Transport: transport}
}

func upstreamURL(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	return base + "/chat/completions"
}

// buildUpstreamBody rewrites the model alias and guarantees usage reporting.
func buildUpstreamBody(raw []byte, upstreamModel string, stream bool) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty request payload")
	}
	var doc map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(raw, &doc); errUnmarshal != nil {
		return nil, fmt.Errorf("decode payload: %w", errUnmarshal)
	}
	modelRaw, _ := json.Marshal(upstreamModel)
	doc["model"] = modelRaw
	doc["stream"] = json.RawMessage(strconv.FormatBool(stream))

	if stream {
		includeUsage := map[string]any{"include_usage": true}
		if existing, ok := doc["stream_options"]; ok && len(existing) > 0 {
			var options map[string]any
			if errUnmarshal := json.Unmarshal(existing, &options); errUnmarshal == nil && options != nil {
				options["include_usage"] = true
				includeUsage = options
			}
		}
		rawOptions, errMarshal := json.Marshal(includeUsage)
		if errMarshal != nil {
			return nil, errMarshal
		}
		doc["stream_options"] = rawOptions
	}

	return json.Marshal(doc)
}

// newUpstreamRequest builds the POST for one upstream. Only transport level
// headers are defaulted here; everything else (API key as a Bearer token plus
// any extra headers such as vendor session hints) comes from the operator's
// upstream definition.
func newUpstreamRequest(ctx context.Context, upstream upstreamConfig, body []byte) (*http.Request, error) {
	req, errNew := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL(upstream.BaseURL), bytes.NewReader(body))
	if errNew != nil {
		return nil, errNew
	}
	for key, value := range upstream.Headers {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		req.Header.Set(key, value)
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "text/event-stream")
	}
	if req.Header.Get("Authorization") == "" && strings.TrimSpace(upstream.APIKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(upstream.APIKey))
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "ttft-retry-plugin/"+pluginVersion)
	}
	req.Header.Set("Connection", "keep-alive")
	return req, nil
}

// ---------------------------------------------------------------------------
// streaming with first-byte deadline + exact retry
// ---------------------------------------------------------------------------

type firstChunk struct {
	reader *bufio.Reader
	line   []byte
	err    error
}

func isSSEDataLine(line []byte) bool {
	trimmed := bytes.TrimLeft(line, " \t")
	return bytes.HasPrefix(trimmed, []byte("data:"))
}

func runStream(ctx context.Context, req executorRequest, streamID string, rid uint64) error {
	cfg := snapshotConfig()
	if len(cfg.upstreams) == 0 {
		return errors.New("no upstream is configured; open the plugin console page and add one")
	}
	requested := strings.ToLower(strings.TrimSpace(req.Model))
	if requested == "" {
		requested = strings.ToLower(strings.TrimSpace(modelFromBody(req.body())))
	}
	upstream, upstreamModel, ok := lookupUpstream(cfg, requested)
	if !ok {
		return fmt.Errorf("no upstream claims model %q", requested)
	}
	if strings.TrimSpace(upstream.BaseURL) == "" {
		return fmt.Errorf("upstream %q has no base_url", upstream.label())
	}
	body, errBuild := buildUpstreamBody(req.body(), upstreamModel, true)
	if errBuild != nil {
		return errBuild
	}

	client := newHTTPClient(cfg.insecure || upstream.Insecure)
	startedAt := time.Now()
	deadline := startedAt.Add(cfg.totalBudget)
	firstByte := upstream.firstByteOr(cfg.firstByte)

	var lastErr error
	for attempt := 1; attempt <= cfg.maxAttempts; attempt++ {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		wait := firstByte
		if attempt == cfg.maxAttempts && remaining > wait {
			// Last attempt: give the upstream the entire remaining budget so a
			// late-but-valid answer is not thrown away.
			wait = remaining
		}
		if wait > remaining {
			wait = remaining
		}
		attemptStart := time.Now()
		logf("rid=%d attempt %d/%d start model=%s upstream=%s wait=%s first_byte=%s", rid, attempt, cfg.maxAttempts, upstreamModel, upstream.label(), wait.Round(time.Millisecond), firstByte)
		errAttempt := streamAttempt(ctx, client, cfg, upstream, body, streamID, wait, attempt, rid)
		if errAttempt == nil {
			if attempt > 1 {
				wasted := attemptStart.Sub(startedAt).Milliseconds()
				logf("rid=%d stream ok model=%s upstream=%s attempts=%d wasted=%dms total=%dms", rid, requested, upstream.label(), attempt, wasted, time.Since(startedAt).Milliseconds())
				pluginMetrics.record("retried_ok", rid, fmt.Sprintf("model=%s upstream=%s attempts=%d wasted=%dms", requested, upstream.label(), attempt, wasted))
			}
			return nil
		}
		lastErr = errAttempt
		logf("rid=%d attempt %d/%d failed after %dms: %v", rid, attempt, cfg.maxAttempts, time.Since(attemptStart).Milliseconds(), errAttempt)
		if !isRetryable(errAttempt) {
			return errAttempt
		}
		if time.Now().After(deadline) {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("first byte deadline exceeded")
	}
	pluginMetrics.record("failed", rid, fmt.Sprintf("model=%s upstream=%s attempts=%d err=%v", requested, upstream.label(), cfg.maxAttempts, lastErr))
	return fmt.Errorf("gave up after %d attempt(s): %w", cfg.maxAttempts, lastErr)
}

func streamAttempt(ctx context.Context, client *http.Client, cfg pluginConfig, upstream upstreamConfig, body []byte, streamID string, wait time.Duration, attempt int, rid uint64) error {
	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()
	attemptStart := time.Now()

	// The deadline must cover the response-header wait too: the upstream often
	// stalls for many seconds before it starts the SSE body, and a timer armed
	// only after client.Do returns would never fire during that stall.
	var timedOut atomic.Bool
	var committed atomic.Bool
	timer := time.AfterFunc(wait, func() {
		if committed.Load() {
			return
		}
		timedOut.Store(true)
		cancelAttempt()
	})
	defer timer.Stop()

	httpReq, errNew := newUpstreamRequest(attemptCtx, upstream, body)
	if errNew != nil {
		return errNew
	}
	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		if timedOut.Load() {
			waited := time.Since(attemptStart).Milliseconds()
			logf("rid=%d header timeout attempt=%d after=%dms", rid, attempt, waited)
			pluginMetrics.record("dropped", rid, fmt.Sprintf("header timeout after %dms (attempt %d)", waited, attempt))
			return retryable(firstByteTimeoutError(wait))
		}
		if attemptCtx.Err() != nil {
			return retryable(fmt.Errorf("request canceled: %w", attemptCtx.Err()))
		}
		return retryable(fmt.Errorf("dial/request failed: %w", errDo))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		statusErr := &upstreamStatusError{status: resp.StatusCode, body: string(snippet)}
		if retryableStatus(resp.StatusCode) {
			return retryable(statusErr)
		}
		return statusErr
	}

	reader := bufio.NewReaderSize(resp.Body, 256*1024)
	firstResult := make(chan firstChunk, 1)
	go func() {
		for {
			line, errRead := reader.ReadBytes('\n')
			if len(line) > 0 && isSSEDataLine(line) {
				firstResult <- firstChunk{reader: reader, line: line}
				return
			}
			if errRead != nil {
				firstResult <- firstChunk{reader: reader, err: errRead}
				return
			}
		}
	}()

	// Keep the downstream client warm while we wait for the upstream. This
	// starts on the very first attempt: a 20s first-byte budget plus a retry
	// would otherwise leave the client silent for far too long.
	stopKeepAlive := make(chan struct{})
	if cfg.keepAlive > 0 {
		go keepAliveLoop(streamID, cfg.commitAfter, cfg.keepAlive, stopKeepAlive)
	}

	var first firstChunk
	select {
	case <-attemptCtx.Done():
		close(stopKeepAlive)
		if timedOut.Load() {
			waited := time.Since(attemptStart).Milliseconds()
			logf("rid=%d first-byte timeout attempt=%d after=%dms", rid, attempt, waited)
			pluginMetrics.record("dropped", rid, fmt.Sprintf("first-byte timeout after %dms (attempt %d)", waited, attempt))
			return retryable(firstByteTimeoutError(wait))
		}
		return retryable(fmt.Errorf("request canceled: %w", attemptCtx.Err()))
	case first = <-firstResult:
		logf("rid=%d got first line attempt=%d len=%d after=%dms", rid, attempt, len(first.line), time.Since(attemptStart).Milliseconds())
	}
	close(stopKeepAlive)
	// Commit: the stream is live now, so the first-byte deadline must not fire.
	committed.Store(true)
	timer.Stop()

	if first.err != nil && len(first.line) == 0 {
		return retryable(fmt.Errorf("stream ended before first byte: %w", first.err))
	}
	if errEmit := emitChunk(streamID, rewriteSSEUsageLine(first.line)); errEmit != nil {
		return errEmit
	}
	logf("rid=%d first byte ok attempt=%d bytes=%d", rid, attempt, len(first.line))

	return pumpStream(streamID, first.reader)
}

func keepAliveLoop(streamID string, delay, interval time.Duration, stop <-chan struct{}) {
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-stop:
			return
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if errEmit := emitChunk(streamID, []byte(": keep-alive\n\n")); errEmit != nil {
				return
			}
		}
	}
}

func pumpStream(streamID string, reader *bufio.Reader) error {
	const flushThreshold = 8 * 1024
	buffer := make([]byte, 0, flushThreshold)

	flush := func() error {
		if len(buffer) == 0 {
			return nil
		}
		if errEmit := emitChunk(streamID, buffer); errEmit != nil {
			return errEmit
		}
		buffer = buffer[:0]
		return nil
	}

	for {
		line, errRead := reader.ReadBytes('\n')
		if len(line) > 0 {
			buffer = append(buffer, rewriteSSEUsageLine(line)...)
			if len(buffer) >= flushThreshold {
				if errFlush := flush(); errFlush != nil {
					return errFlush
				}
			}
		}
		if errRead != nil {
			if errFlush := flush(); errFlush != nil {
				return errFlush
			}
			if errors.Is(errRead, io.EOF) {
				return nil
			}
			// A truncated stream is not retried: the client already got bytes.
			return fmt.Errorf("stream read failed after first byte: %w", errRead)
		}
	}
}

// ---------------------------------------------------------------------------
// non-streaming
// ---------------------------------------------------------------------------

func runNonStream(ctx context.Context, req executorRequest) ([]byte, error) {
	cfg := snapshotConfig()
	if len(cfg.upstreams) == 0 {
		return nil, errors.New("no upstream is configured; open the plugin console page and add one")
	}
	requested := strings.ToLower(strings.TrimSpace(req.Model))
	if requested == "" {
		requested = strings.ToLower(strings.TrimSpace(modelFromBody(req.body())))
	}
	upstream, upstreamModel, ok := lookupUpstream(cfg, requested)
	if !ok {
		return nil, fmt.Errorf("no upstream claims model %q", requested)
	}
	if strings.TrimSpace(upstream.BaseURL) == "" {
		return nil, fmt.Errorf("upstream %q has no base_url", upstream.label())
	}
	body, errBuild := buildUpstreamBody(req.body(), upstreamModel, false)
	if errBuild != nil {
		return nil, errBuild
	}

	client := newHTTPClient(cfg.insecure || upstream.Insecure)
	deadline := time.Now().Add(cfg.totalBudget)
	firstByte := upstream.firstByteOr(cfg.firstByte)
	var lastErr error
	for attempt := 1; attempt <= cfg.maxAttempts; attempt++ {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		wait := firstByte
		if attempt == cfg.maxAttempts && remaining > wait {
			wait = remaining
		}
		if wait > remaining {
			wait = remaining
		}
		payload, errAttempt := nonStreamAttempt(ctx, client, cfg, upstream, body, wait)
		if errAttempt == nil {
			pluginMetrics.record("served", 0, fmt.Sprintf("model=%s upstream=%s attempts=%d", requested, upstream.label(), attempt))
			return rewriteJSONUsageCost(payload), nil
		}
		lastErr = errAttempt
		logf("execute attempt %d/%d model=%s upstream=%s elapsed err=%v", attempt, cfg.maxAttempts, requested, upstream.label(), errAttempt)
		if !isRetryable(errAttempt) {
			return nil, errAttempt
		}
	}
	if lastErr == nil {
		lastErr = errors.New("first byte deadline exceeded")
	}
	pluginMetrics.record("failed", 0, fmt.Sprintf("non-stream model=%s upstream=%s attempts=%d err=%v", requested, upstream.label(), cfg.maxAttempts, lastErr))
	return nil, fmt.Errorf("gave up after %d attempt(s): %w", cfg.maxAttempts, lastErr)
}

func nonStreamAttempt(ctx context.Context, client *http.Client, cfg pluginConfig, upstream upstreamConfig, body []byte, wait time.Duration) ([]byte, error) {
	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()

	httpReq, errNew := newUpstreamRequest(attemptCtx, upstream, body)
	if errNew != nil {
		return nil, errNew
	}
	httpReq.Header.Set("Accept", "application/json")

	var timedOut atomic.Bool
	timer := time.AfterFunc(wait, func() {
		timedOut.Store(true)
		cancelAttempt()
	})
	defer timer.Stop()

	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		if timedOut.Load() {
			pluginMetrics.record("dropped", 0, fmt.Sprintf("non-stream timeout after %dms", wait.Milliseconds()))
			return nil, retryable(firstByteTimeoutError(wait))
		}
		return nil, retryable(fmt.Errorf("dial/request failed: %w", errDo))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	payload, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		if timedOut.Load() {
			return nil, retryable(firstByteTimeoutError(wait))
		}
		return nil, retryable(fmt.Errorf("read response: %w", errRead))
	}
	timer.Stop()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		statusErr := &upstreamStatusError{status: resp.StatusCode, body: string(payload)}
		if retryableStatus(resp.StatusCode) {
			return nil, retryable(statusErr)
		}
		return nil, statusErr
	}
	return payload, nil
}

// ---------------------------------------------------------------------------
// C ABI
// ---------------------------------------------------------------------------

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	// The host may call shutdown() and later re-init the same mapped image
	// (disable/enable in the GUI); stale flags must not survive into the
	// fresh lifecycle, or every execute_stream would return 503 silently.
	shuttingDown.Store(false)
	C.store_host_api(host)
	plugin.abi_version = C.uint32_t(abiVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	logf("init abi=%d", abiVersion)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil {
		writeResponse(response, errorEnvelope("invalid_method", "method is required", 0))
		return 1
	}
	var rawRequest []byte
	if request != nil && requestLen > 0 {
		rawRequest = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw, errHandle := handleMethod(C.GoString(method), rawRequest)
	if errHandle != nil {
		writeResponse(response, errorEnvelope("plugin_error", errHandle.Error(), 0))
		return 1
	}
	writeResponse(response, raw)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, len C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
	_ = len
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {
	shuttingDown.Store(true)
	closeLog()
}

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
