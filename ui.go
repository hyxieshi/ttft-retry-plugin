package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// management API registration
//
// The plugin exposes one browser-navigable resource route (GET, no management
// key required, served at /v0/resource/plugins/ttft-retry/console) that renders
// the settings page. Everything the plugin needs - upstream endpoints, their
// credentials and the model aliases routed to them - is edited there and
// persisted to ttft-retry-settings.json next to the gateway executable, so the
// operator never has to touch config.yaml.
// ---------------------------------------------------------------------------

const (
	methodManagementRegister = "management.register"
	methodManagementHandle   = "management.handle"

	resourceMenuTitle = "TTFT 首字重试"
	settingsFileName  = "ttft-retry-settings.json"
)

type managementRoute struct {
	Method      string `json:"Method,omitempty"`
	Path        string `json:"Path"`
	Menu        string `json:"Menu,omitempty"`
	Description string `json:"Description,omitempty"`
}

type managementRegistration struct {
	Routes    []managementRoute `json:"routes,omitempty"`
	Resources []managementRoute `json:"resources,omitempty"`
}

type managementRequest struct {
	Method  string
	Path    string
	Headers http.Header
	Query   url.Values
	Body    []byte
}

type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

// uiToken guards the mutating resource endpoints against cross-site GET
// requests: an attacker cannot read the page cross-origin and therefore cannot
// learn the token.
var uiToken = newUIToken()

func newUIToken() string {
	buf := make([]byte, 16)
	if _, errRead := rand.Read(buf); errRead != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func handleManagementRegister() ([]byte, error) {
	resp := managementRegistration{
		Resources: []managementRoute{
			{
				Path:        "/console",
				Menu:        resourceMenuTitle,
				Description: "配置上游与接管模型、调整首字超时重试参数，无需编辑 config.yaml",
			},
			{Path: "/save"},
			{Path: "/reset"},
			{Path: "/state"},
		},
	}
	return okEnvelopeResult(resp), nil
}

func handleManagementHandle(request []byte) ([]byte, error) {
	var req managementRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	resp := routeManagement(req)
	headers := resp.Headers
	if headers == nil {
		headers = http.Header{}
	}
	return okEnvelopeResult(managementResponse{
		StatusCode: resp.StatusCode,
		Headers:    headers,
		Body:       resp.Body,
	}), nil
}

func routeManagement(req managementRequest) managementResponse {
	segment := lastPathSegment(req.Path)
	switch segment {
	case "", "console":
		return htmlResponse(200, renderConsolePage(req.Query))
	case "save":
		return handleUISave(req.Query)
	case "reset":
		return handleUIReset(req.Query)
	case "state":
		return jsonResponse(200, currentStateJSON())
	default:
		return htmlResponse(404, `<html><body style="font-family:system-ui;padding:24px">未知页面</body></html>`)
	}
}

func lastPathSegment(path string) string {
	path = strings.TrimSpace(path)
	if idx := strings.Index(path, "?"); idx >= 0 {
		path = path[:idx]
	}
	path = strings.TrimRight(path, "/")
	if idx := strings.LastIndex(path, "/"); idx >= 0 {
		path = path[idx+1:]
	}
	return path
}

func htmlResponse(status int, body string) managementResponse {
	return managementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":           []string{"text/html; charset=utf-8"},
			"Cache-Control":          []string{"no-store"},
			"X-Content-Type-Options": []string{"nosniff"},
		},
		Body: []byte(body),
	}
}

func jsonResponse(status int, body []byte) managementResponse {
	return managementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":  []string{"application/json; charset=utf-8"},
			"Cache-Control": []string{"no-store"},
		},
		Body: body,
	}
}

func redirectConsole(query string) managementResponse {
	target := "/v0/resource/plugins/" + pluginID + "/console"
	if query != "" {
		target += "?" + query
	}
	return managementResponse{
		StatusCode: 303,
		Headers:    http.Header{"Location": []string{target}},
	}
}

// ---------------------------------------------------------------------------
// persisted settings
// ---------------------------------------------------------------------------

// uiUpstream is the on-disk shape of one upstream. Headers and Models are plain
// maps so the file stays hand-editable.
// uiSettings is the persisted sidecar file. It deliberately stores no base
// URLs and no API keys: upstreams are synthesized live from the gateway
// services named in Picks, so credentials never leave config.yaml.
type uiSettings struct {
	FirstByteMS   int  `json:"first_byte_ms"`
	MaxAttempts   int  `json:"max_attempts"`
	TotalMS       int  `json:"total_ms"`
	CommitAfterMS int  `json:"commit_after_ms"`
	KeepAliveMS   int  `json:"keepalive_ms"`
	Debug         bool `json:"debug"`
	// Picks are gateway-service selections ("service::client-model"); the
	// connection details are resolved from config.yaml at runtime, never stored.
	Picks []string `json:"picks,omitempty"`
}

func settingsPath() string {
	if custom := strings.TrimSpace(os.Getenv("TTFT_RETRY_SETTINGS")); custom != "" {
		return custom
	}
	exe, errExe := os.Executable()
	if errExe != nil {
		return filepath.Join(os.TempDir(), settingsFileName)
	}
	return filepath.Join(filepath.Dir(exe), settingsFileName)
}

func loadSettingsFile() (*uiSettings, error) {
	raw, errRead := os.ReadFile(settingsPath())
	if errRead != nil {
		return nil, errRead
	}
	var parsed uiSettings
	if errUnmarshal := json.Unmarshal(raw, &parsed); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	return &parsed, nil
}

func saveSettingsFile(settings uiSettings) error {
	raw, errMarshal := json.MarshalIndent(settings, "", "  ")
	if errMarshal != nil {
		return errMarshal
	}
	raw = append(raw, '\n')
	path := settingsPath()
	tempPath := path + ".tmp"
	if errWrite := os.WriteFile(tempPath, raw, 0o600); errWrite != nil {
		return errWrite
	}
	if errRename := os.Rename(tempPath, path); errRename != nil {
		_ = os.Remove(tempPath)
		return errRename
	}
	return nil
}

func settingsFromConfig(cfg pluginConfig) uiSettings {
	settings := uiSettings{
		FirstByteMS:   int(cfg.firstByte / time.Millisecond),
		MaxAttempts:   cfg.maxAttempts,
		TotalMS:       int(cfg.totalBudget / time.Millisecond),
		CommitAfterMS: int(cfg.commitAfter / time.Millisecond),
		KeepAliveMS:   int(cfg.keepAlive / time.Millisecond),
		Debug:         cfg.debug,
	}
	if len(cfg.picks) > 0 {
		settings.Picks = append([]string(nil), cfg.picks...)
	}
	return settings
}

// validateSettings clamps the values a settings form can submit.
func validateSettings(settings uiSettings) (uiSettings, []string) {
	var notes []string
	clamp := func(label string, value int, min, max int) int {
		if value < min {
			notes = append(notes, fmt.Sprintf("%s 小于 %d，已改为 %d", label, min, min))
			return min
		}
		if value > max {
			notes = append(notes, fmt.Sprintf("%s 大于 %d，已改为 %d", label, max, max))
			return max
		}
		return value
	}
	settings.FirstByteMS = clamp("first_byte_ms", settings.FirstByteMS, 500, 600000)
	settings.MaxAttempts = clamp("max_attempts", settings.MaxAttempts, 1, 10)
	settings.TotalMS = clamp("total_ms", settings.TotalMS, settings.FirstByteMS, 1800000)
	settings.CommitAfterMS = clamp("commit_after_ms", settings.CommitAfterMS, 0, 60000)
	settings.KeepAliveMS = clamp("keepalive_ms", settings.KeepAliveMS, 500, 60000)

	seenPick := map[string]bool{}
	cleanPicks := make([]string, 0, len(settings.Picks))
	for _, pick := range settings.Picks {
		pick = strings.TrimSpace(pick)
		if pick == "" || seenPick[strings.ToLower(pick)] {
			continue
		}
		if _, _, ok := splitPick(pick); !ok {
			notes = append(notes, "勾选值格式无法识别，已丢弃: "+pick)
			continue
		}
		seenPick[strings.ToLower(pick)] = true
		cleanPicks = append(cleanPicks, pick)
	}
	settings.Picks = cleanPicks
	if len(cleanPicks) == 0 {
		notes = append(notes, "没有勾选任何网关服务模型；插件不会接管请求")
	}
	return settings, notes
}

// applyUISettings overlays the persisted file on top of the in-memory config.
func applyUISettings() {
	settings, errLoad := loadSettingsFile()
	if errLoad != nil || settings == nil {
		return
	}
	applySettingsToRuntime(*settings)
}

func applySettingsToRuntime(settings uiSettings) {
	cfgMu.Lock()
	current.firstByte = time.Duration(settings.FirstByteMS) * time.Millisecond
	current.maxAttempts = settings.MaxAttempts
	current.totalBudget = time.Duration(settings.TotalMS) * time.Millisecond
	current.commitAfter = time.Duration(settings.CommitAfterMS) * time.Millisecond
	current.keepAlive = time.Duration(settings.KeepAliveMS) * time.Millisecond
	current.debug = settings.Debug
	synthesized, notes := upstreamsFromPicks(settings.Picks)
	for _, note := range notes {
		logf("service pick skipped: %s", note)
	}
	// Gateway-service picks are the only source of upstreams; unchecking
	// everything means the plugin routes nothing.
	current.upstreams = synthesized
	current.picks = append([]string(nil), settings.Picks...)
	cfgMu.Unlock()
	debugOn.Store(settings.Debug)
	if len(synthesized) > 0 {
		logf("service picks applied: %s -> %s", picksSummary(settings.Picks), upstreamsSummary(synthesized))
	}
}

func handleUISave(query url.Values) managementResponse {
	if query.Get("t") != uiToken {
		return htmlResponse(403, `<html><body style="font-family:system-ui;padding:24px">令牌无效，请从网关插件菜单重新打开本页。</body></html>`)
	}
	rawConfig := strings.TrimSpace(query.Get("cfg"))
	var submitted uiSettings
	if rawConfig != "" {
		if errUnmarshal := json.Unmarshal([]byte(rawConfig), &submitted); errUnmarshal != nil {
			return redirectConsole("err=" + url.QueryEscape("配置格式错误: "+errUnmarshal.Error()) + "&t=" + uiToken)
		}
	} else {
		// No JSON payload: accept the flat global fields so the page still works
		// without JavaScript. Service picks come straight from the submitted
		// checkboxes; when the box group is absent from the query the previous
		// selection is kept.
		existing := settingsFromConfig(snapshotConfig())
		submitted = uiSettings{
			FirstByteMS:   atoiOr(query.Get("first_byte_ms"), existing.FirstByteMS),
			MaxAttempts:   atoiOr(query.Get("max_attempts"), existing.MaxAttempts),
			TotalMS:       atoiOr(query.Get("total_ms"), existing.TotalMS),
			CommitAfterMS: atoiOr(query.Get("commit_after_ms"), existing.CommitAfterMS),
			KeepAliveMS:   atoiOr(query.Get("keepalive_ms"), existing.KeepAliveMS),
			Debug:         query.Get("debug") == "on" || query.Get("debug") == "1" || query.Get("debug") == "true",
		}
		if picks, ok := query["pick"]; ok {
			submitted.Picks = picks
		} else {
			submitted.Picks = existing.Picks
		}
	}
	settings, notes := validateSettings(submitted)
	if errSave := saveSettingsFile(settings); errSave != nil {
		logf("ui save failed: %v", errSave)
		return redirectConsole("err=" + url.QueryEscape("保存失败: "+errSave.Error()) + "&t=" + uiToken)
	}
	applySettingsToRuntime(settings)
	logf("ui config applied: settings=%s upstreams=%s first_byte=%dms attempts=%d total=%dms commit_after=%dms keepalive=%dms debug=%t",
		settingsPath(), upstreamsSummary(snapshotConfig().upstreams), settings.FirstByteMS, settings.MaxAttempts, settings.TotalMS, settings.CommitAfterMS, settings.KeepAliveMS, settings.Debug)
	message := fmt.Sprintf("已保存并生效：%d 个服务勾选 / %d 个接管模型 / 首字 %dms / 尝试 %d 次 / 总预算 %dms",
		len(settings.Picks), routedModelCount(snapshotConfig()), settings.FirstByteMS, settings.MaxAttempts, settings.TotalMS)
	if len(notes) > 0 {
		message += "（" + strings.Join(notes, "；") + "）"
	}
	return redirectConsole("ok=" + url.QueryEscape(message) + "&t=" + uiToken)
}

func handleUIReset(query url.Values) managementResponse {
	if query.Get("t") != uiToken {
		return htmlResponse(403, `<html><body style="font-family:system-ui;padding:24px">令牌无效，请从网关插件菜单重新打开本页。</body></html>`)
	}
	if errRemove := os.Remove(settingsPath()); errRemove != nil && !os.IsNotExist(errRemove) {
		return redirectConsole("err=" + url.QueryEscape("删除设置文件失败: "+errRemove.Error()) + "&t=" + uiToken)
	}
	// Rebuild the runtime config from the host-provided YAML defaults.
	cfgMu.RLock()
	raw := lastConfigYAML
	cfgMu.RUnlock()
	applyConfigYAML(raw)
	logf("ui settings reset: removed %s, back to config.yaml defaults", settingsPath())
	return redirectConsole("ok=" + url.QueryEscape("已恢复 config.yaml 中的默认值") + "&t=" + uiToken)
}

func atoiOr(value string, fallback int) int {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	var parsed int
	if _, errScan := fmt.Sscanf(value, "%d", &parsed); errScan != nil {
		return fallback
	}
	return parsed
}

// ---------------------------------------------------------------------------
// statistics
// ---------------------------------------------------------------------------

type pluginEvent struct {
	At     time.Time
	Kind   string
	RID    uint64
	Detail string
}

type pluginStats struct {
	mu       sync.Mutex
	hijack   int64
	dropped  int64
	retried  int64
	failed   int64
	served   int64
	events   []pluginEvent
	maxEvent int
}

var pluginMetrics = &pluginStats{maxEvent: 40}

func (s *pluginStats) record(kind string, rid uint64, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "hijack":
		s.hijack++
	case "dropped":
		s.dropped++
	case "retried_ok":
		s.retried++
	case "failed":
		s.failed++
	case "served":
		s.served++
	}
	// Hijacks are counted only: recording them would flood the event table with
	// one row per request.
	if kind != "hijack" {
		if len(s.events) >= s.maxEvent {
			s.events = s.events[1:]
		}
		s.events = append(s.events, pluginEvent{At: time.Now(), Kind: kind, RID: rid, Detail: detail})
	}
}

func (s *pluginStats) snapshot() (int64, int64, int64, int64, int64, []pluginEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	events := append([]pluginEvent(nil), s.events...)
	return s.hijack, s.dropped, s.retried, s.failed, s.served, events
}

type stateSnapshot struct {
	Config map[string]any `json:"config"`
	Source map[string]any `json:"source"`
	Stats  map[string]any `json:"stats"`
}

func currentStateJSON() []byte {
	cfg := snapshotConfig()
	hijack, dropped, retried, failed, served, events := pluginMetrics.snapshot()
	upstreams := make([]map[string]any, 0, len(cfg.upstreams))
	for _, upstream := range cfg.upstreams {
		// No base_url / api_key / header values here: the state endpoint must
		// never echo credentials or routing hints, even masked. Only the header
		// names are reported so operators can tell a service is configured.
		headerNames := make([]string, 0, len(upstream.Headers))
		for key := range upstream.Headers {
			headerNames = append(headerNames, key)
		}
		sort.Strings(headerNames)
		upstreams = append(upstreams, map[string]any{
			"name":          upstream.label(),
			"header_names":  headerNames,
			"models":        upstream.Models,
			"first_byte_ms": int(upstream.FirstByte / time.Millisecond),
			"insecure":      upstream.Insecure,
			"from_service":  upstream.fromService,
		})
	}
	state := stateSnapshot{
		Config: map[string]any{
			"upstreams":       upstreams,
			"picks":           cfg.picks,
			"first_byte_ms":   int(cfg.firstByte / time.Millisecond),
			"max_attempts":    cfg.maxAttempts,
			"total_ms":        int(cfg.totalBudget / time.Millisecond),
			"commit_after_ms": int(cfg.commitAfter / time.Millisecond),
			"keepalive_ms":    int(cfg.keepAlive / time.Millisecond),
			"debug":           cfg.debug,
			"enabled":         routeEnabled.Load(),
		},
		Source: map[string]any{
			"config_yaml":   configFilePath(),
			"settings_file": settingsPath(),
			"version":       pluginVersion,
		},
		Stats: map[string]any{
			"hijacked":   hijack,
			"dropped":    dropped,
			"retried_ok": retried,
			"failed":     failed,
			"served":     served,
			"events":     events,
		},
	}
	raw, errMarshal := json.MarshalIndent(state, "", "  ")
	if errMarshal != nil {
		return []byte(`{}`)
	}
	return raw
}

// ---------------------------------------------------------------------------
// console page
// ---------------------------------------------------------------------------

const consoleStyle = `<style>
:root{color-scheme:dark;--bg:#0f1117;--fg:#e6e8ef;--sub:#8b93a7;--faint:#6b7388;--card:#171a23;--line:#242936;--line2:#212632;--input:#0d1017;--border:#2b3142;--accent:#4f7cff;--accent-fg:#fff;--ghost:#232838;--ghost-fg:#c3c9d8;--danger-bg:#3a1d22;--danger-fg:#ff9aa5;--ok-bg:#16301f;--ok-line:#245c39;--ok-fg:#8ee6a8;--err-bg:#33181b;--err-line:#6b2b32;--h2:#aeb6cc;--tab-bg:#12151d;--tab-active-bg:#1d2740;--tab-active-fg:#fff;--cnt-bg:#0d1017;--cnt-fg:#8b93a7;--scroll:#3a4152;--tabsbar:#0b0d12;--mono:#9aa3b8;--dd:#cdd3e2;--pill-bg:#e8ecf5;--pill-fg:#10131b;--hover-fg:#cdd3e2;--hover-border:#3a4152}
:root.light{color-scheme:light;--bg:#f5f6f9;--fg:#1c2130;--sub:#5b6474;--faint:#7a8496;--card:#ffffff;--line:#e2e6ee;--line2:#e8ebf2;--input:#f7f8fb;--border:#cfd6e4;--accent:#3b6ef6;--accent-fg:#ffffff;--ghost:#e8ebf2;--ghost-fg:#3a4152;--danger-bg:#fdecee;--danger-fg:#c62839;--ok-bg:#e7f6ec;--ok-line:#a7d8b8;--ok-fg:#187a35;--err-bg:#fdecee;--err-line:#f0b4bb;--h2:#4a5568;--tab-bg:#f2f4f8;--tab-active-bg:#dbe7ff;--tab-active-fg:#1d4ed8;--cnt-bg:#e8ebf2;--cnt-fg:#5b6474;--scroll:#c3c9d8;--tabsbar:#f5f6f9;--mono:#54607a;--dd:#333c52;--pill-bg:#1c2130;--pill-fg:#f5f6f9;--hover-fg:#1c2130;--hover-border:#c3c9d8}
*{box-sizing:border-box}
body{margin:0;padding:28px 20px 60px;background:var(--bg);color:var(--fg);font:14px/1.6 -apple-system,"Segoe UI",system-ui,"Microsoft YaHei",sans-serif}
.wrap{max-width:960px;margin:0 auto}
h1{font-size:20px;margin:0 0 4px}
.head-row{display:flex;justify-content:space-between;align-items:flex-start;gap:12px}
.theme-seg{display:flex;gap:2px;background:var(--tab-bg);border:1px solid var(--line);border-radius:999px;padding:2px;flex:none}
.theme-seg button{background:transparent;color:var(--sub);padding:4px 12px;font-size:12px;font-weight:500;border-radius:999px}
.theme-seg button.on{background:var(--accent);color:var(--accent-fg)}
.sub{color:var(--sub);font-size:13px;margin-bottom:22px}
.card{background:var(--card);border:1px solid var(--line);border-radius:12px;padding:20px 22px;margin-bottom:18px}
.card h2{font-size:14px;margin:0 0 16px;color:var(--h2);font-weight:600;letter-spacing:.04em;text-transform:uppercase}
.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(200px,1fr));gap:16px}
label{display:block;font-size:12px;color:var(--sub);margin-bottom:6px}
input[type=number],input[type=text],input[type=password],textarea{width:100%;padding:9px 11px;border-radius:8px;border:1px solid var(--border);background:var(--input);color:var(--fg);font-size:13px;font-family:inherit}
textarea{min-height:74px;resize:vertical;font-family:ui-monospace,Consolas,monospace;font-size:12px;line-height:1.5}
input:focus,textarea:focus{outline:none;border-color:var(--accent)}
.hint{font-size:11px;color:var(--faint);margin-top:6px}
.check{display:flex;align-items:center;gap:8px;margin-top:14px}
.check label{margin:0;font-size:13px;color:var(--fg)}
.actions{display:flex;gap:12px;margin-top:22px;flex-wrap:wrap}
button{cursor:pointer;border:none;border-radius:8px;padding:10px 20px;font-size:13px;font-weight:600}
.primary{background:var(--accent);color:var(--accent-fg)}
.ghost{background:var(--ghost);color:var(--ghost-fg)}
.small{padding:6px 12px;font-size:12px}
.danger{background:var(--danger-bg);color:var(--danger-fg)}
.notice{padding:11px 14px;border-radius:8px;margin-bottom:18px;font-size:13px}
.ok{background:var(--ok-bg);border:1px solid var(--ok-line);color:var(--ok-fg)}
.err{background:var(--err-bg);border:1px solid var(--err-line);color:var(--danger-fg)}
.metrics{display:grid;grid-template-columns:repeat(auto-fit,minmax(120px,1fr));gap:12px}
.metric{background:var(--input);border-radius:10px;padding:14px;text-align:center}
.metric b{display:block;font-size:22px;font-weight:700}
.metric span{font-size:11px;color:var(--sub)}
table{width:100%;border-collapse:collapse;font-size:12px}
th,td{text-align:left;padding:7px 8px;border-bottom:1px solid var(--line2)}
th{color:var(--sub);font-weight:500}
td.mono,.mono{font-family:ui-monospace,Consolas,monospace;color:var(--mono);font-size:12px;word-break:break-all}
dl{display:grid;grid-template-columns:130px 1fr;gap:8px 14px;margin:0;font-size:12.5px}
dt{color:var(--sub)}
dd{margin:0;color:var(--dd);word-break:break-all}
.up{border:1px solid var(--line);border-radius:10px;padding:16px;margin-bottom:14px;background:var(--tab-bg)}
.up-head{display:flex;justify-content:space-between;align-items:center;gap:12px;margin-bottom:14px}
.up-head strong{font-size:13px;color:var(--dd)}
.up-head .tag{font-size:11px;color:var(--faint);font-weight:400;margin-left:8px}
.half{display:grid;grid-template-columns:1fr 1fr;gap:14px}
.svc-wrap{display:grid;grid-template-columns:180px 1fr;gap:16px;align-items:start}
.svc-nav{display:flex;flex-direction:column;gap:6px;position:sticky;top:12px}
.svc-tab{background:var(--tab-bg);border:1px solid var(--line);color:var(--ghost-fg);text-align:left;padding:9px 12px;display:flex;justify-content:space-between;align-items:center;gap:8px}
.svc-tab.active{background:var(--tab-active-bg);border-color:var(--accent);color:var(--tab-active-fg)}
.svc-tab .cnt{font-size:11px;color:var(--cnt-fg);background:var(--cnt-bg);border-radius:10px;padding:1px 8px;min-width:18px;text-align:center}
.svc-tab.active .cnt{color:var(--tab-active-fg)}
.svc-panel{display:none}
.svc-panel.active{display:block}
.svc-panels{max-height:420px;overflow-y:auto;padding-right:6px;scrollbar-width:thin;scrollbar-color:var(--scroll) transparent}
.svc-panels::-webkit-scrollbar{width:8px}
.svc-panels::-webkit-scrollbar-thumb{background:var(--scroll);border-radius:4px}
.picks-bar{font-size:12px;color:var(--sub);margin:0 0 14px;display:flex;flex-wrap:wrap;gap:8px;align-items:center}
.chip{display:inline-flex;align-items:center;gap:6px;background:var(--ok-bg);border:1px solid var(--ok-line);color:var(--ok-fg);border-radius:14px;padding:3px 11px;font-size:12px}
.chip.js{cursor:pointer}
.chip.js b{color:var(--danger-fg);font-weight:700}
.chip.js:hover{border-color:var(--ok-fg)}
.tabs{display:flex;gap:8px;flex-wrap:wrap;margin:0 0 16px;position:sticky;top:0;background:var(--tabsbar);padding:10px 0;z-index:5}
.tab{background:var(--tab-bg);border:1px solid var(--line);color:var(--sub);padding:8px 18px;font-size:13px;border-radius:999px;cursor:pointer}
.tab:hover{color:var(--hover-fg);border-color:var(--hover-border)}
.tab.active{background:var(--pill-bg);border-color:var(--pill-bg);color:var(--pill-fg);font-weight:600}
.tabpanel{display:none}
.tabpanel.active{display:block}
.presets{display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin:0 0 8px}
.presets .lab{font-size:12px;color:var(--sub);margin-right:2px}
.preset{background:var(--tab-bg);border:1px solid var(--line);color:var(--sub);padding:6px 14px;font-size:12px;border-radius:999px;font-weight:500}
.preset:hover{color:var(--hover-fg);border-color:var(--hover-border)}
.preset.active{background:var(--accent);border-color:var(--accent);color:var(--accent-fg);font-weight:600}
.preset-sum{font-size:11px;color:var(--faint);margin:0 0 18px}
@media(max-width:640px){.half{grid-template-columns:1fr}.svc-wrap{grid-template-columns:1fr}.svc-nav{position:static;flex-direction:row;flex-wrap:wrap}.tab{padding:7px 12px;font-size:12px}}
</style>`

// themeBootstrap runs before first paint: applies the saved theme (or the
// host's, when in auto mode) to <html> so the page never flashes dark.
const themeBootstrap = `<script>
(function(){
  var KEY='ttft-retry-theme';
  function hostLight(){
    try{if(window.matchMedia&&matchMedia('(prefers-color-scheme: light)').matches)return true;}catch(e){}
    try{
      if(window.parent&&window.parent!==window){
        var c=getComputedStyle(window.parent.document.documentElement).backgroundColor;
        var m=c.match(/(\d+)[^\d]+(\d+)[^\d]+(\d+)/);
        if(m){return (0.299*+m[1]+0.587*+m[2]+0.711*+m[3])>160;}
      }
    }catch(e){}
    return false;
  }
  var saved='auto';
  try{saved=localStorage.getItem(KEY)||'auto';}catch(e){}
  if(saved==='light'||(saved==='auto'&&hostLight()))document.documentElement.classList.add('light');
})();
</script>`

func renderConsolePage(query url.Values) string {
	cfg := snapshotConfig()
	hijack, dropped, retried, failed, served, events := pluginMetrics.snapshot()
	notice := strings.TrimSpace(query.Get("ok"))
	problem := strings.TrimSpace(query.Get("err"))

	settingsOnFile := "否（当前使用 config.yaml 中的值）"
	if fileSettings, errLoad := loadSettingsFile(); errLoad == nil && fileSettings != nil {
		settingsOnFile = fmt.Sprintf("是（%s）", settingsPath())
	}

	var builder strings.Builder
	builder.WriteString(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>TTFT 首字重试</title>` + consoleStyle + themeBootstrap + `</head><body><div class="wrap">
<div class="head-row"><h1>TTFT 首字重试</h1>
<div class="theme-seg" id="theme-seg" title="主题：自动=跟随宿主/系统"><button type="button" data-v="auto">自动</button><button type="button" data-v="dark">暗</button><button type="button" data-v="light">亮</button></div></div>
<div class="sub">首字迟迟不来的请求会被整条丢弃后原样重发（同一个上游、同一份请求体，前缀缓存不丢）；第一个字节一到就锁定这一条连接，不再切换。上游不在此保存：全部实时取自网关已配置的服务，在「接管模型」里勾选即可。</div>`)

	if notice != "" {
		builder.WriteString(`<div class="notice ok">` + htmlEscape(notice) + `</div>`)
	}
	if problem != "" {
		builder.WriteString(`<div class="notice err">` + htmlEscape(problem) + `</div>`)
	}

	activeTab := "tab-models"
	switch query.Get("tab") {
	case "policy", "status", "about":
		activeTab = "tab-" + query.Get("tab")
	}

	builder.WriteString(`<noscript><style>.tabs{display:none}.tabpanel{display:block !important}</style></noscript>
<form id="f" method="get" action="/v0/resource/plugins/` + pluginID + `/save" novalidate>
<input type="hidden" name="t" value="` + uiToken + `">
<input type="hidden" name="cfg" id="cfg" value="">
<nav class="tabs">
<button class="tab` + tabActive(activeTab, "tab-models") + `" type="button" data-tab="tab-models">接管模型</button>
<button class="tab` + tabActive(activeTab, "tab-policy") + `" type="button" data-tab="tab-policy">重试策略</button>
<button class="tab` + tabActive(activeTab, "tab-status") + `" type="button" data-tab="tab-status">运行状态</button>
<button class="tab` + tabActive(activeTab, "tab-about") + `" type="button" data-tab="tab-about">关于</button>
</nav>
<div class="tabpanel` + tabActive(activeTab, "tab-models") + `" id="tab-models">` + renderServicesCard(cfg) + `
<div class="actions">
<button class="primary" type="submit">保存并立即生效</button>
</div>
</div>
<div class="tabpanel` + tabActive(activeTab, "tab-policy") + `" id="tab-policy">
<div class="card"><h2>重试策略</h2>
<div class="presets" id="presets"><span class="lab">预设</span>
<button class="preset" type="button" data-preset="conservative">保守</button>
<button class="preset" type="button" data-preset="balanced">均衡（推荐）</button>
<button class="preset" type="button" data-preset="aggressive">激进</button>
<button class="preset" type="button" data-preset="custom">自定义</button>
</div>
<div class="preset-sum" id="preset-sum"></div>
<div class="grid">
<div><label>首字超时（毫秒）</label><input type="number" name="first_byte_ms" min="500" max="600000" step="500" value="` + fmt.Sprint(int(cfg.firstByte/time.Millisecond)) + `"><div class="hint">超过这个时间没等到第一个字节就丢弃重发</div></div>
<div><label>最多尝试次数</label><input type="number" name="max_attempts" min="1" max="10" value="` + fmt.Sprint(cfg.maxAttempts) + `"><div class="hint">默认 3 次</div></div>
<div><label>总时间预算（毫秒）</label><input type="number" name="total_ms" min="1000" max="1800000" step="1000" value="` + fmt.Sprint(int(cfg.totalBudget/time.Millisecond)) + `"><div class="hint">所有尝试加起来的上限，最后一次尝试会吃满剩余预算</div></div>
<div><label>提交前静默（毫秒）</label><input type="number" name="commit_after_ms" min="0" max="60000" step="100" value="` + fmt.Sprint(int(cfg.commitAfter/time.Millisecond)) + `"><div class="hint">这么久还没数据才开始给客户端发保活注释</div></div>
<div><label>保活间隔（毫秒）</label><input type="number" name="keepalive_ms" min="500" max="60000" step="500" value="` + fmt.Sprint(int(cfg.keepAlive/time.Millisecond)) + `"><div class="hint">防止客户端自己先超时</div></div>
</div>
<div class="check"><input type="checkbox" id="debug" name="debug" ` + checked(cfg.debug) + `><label for="debug">输出调试日志</label></div>
<div class="actions">
<button class="primary" type="submit">保存并立即生效</button>
<button class="ghost" type="submit" formaction="/v0/resource/plugins/` + pluginID + `/reset">恢复 config.yaml 默认值</button>
</div>
</div>
</div>
</form>`)

	builder.WriteString(`<div class="tabpanel` + tabActive(activeTab, "tab-status") + `" id="tab-status">
<div class="card"><h2>运行统计</h2><div class="metrics">
<div class="metric"><b>` + fmt.Sprint(hijack) + `</b><span>接管请求</span></div>
<div class="metric"><b>` + fmt.Sprint(dropped) + `</b><span>丢弃的尝试</span></div>
<div class="metric"><b>` + fmt.Sprint(retried) + `</b><span>重试后成功</span></div>
<div class="metric"><b>` + fmt.Sprint(failed) + `</b><span>最终失败</span></div>
<div class="metric"><b>` + fmt.Sprint(served) + `</b><span>非流式完成</span></div>
</div></div>`)

	builder.WriteString(`<div class="card"><h2>最近事件</h2>`)
	if len(events) == 0 {
		builder.WriteString(`<div class="sub" style="margin:0">还没有事件。等第一个走插件的请求。</div>`)
	} else {
		builder.WriteString(`<table><thead><tr><th style="width:88px">时间</th><th style="width:60px">请求</th><th style="width:110px">类型</th><th>说明</th></tr></thead><tbody>`)
		for idx := len(events) - 1; idx >= 0; idx-- {
			event := events[idx]
			ridLabel := "—"
			if event.RID > 0 {
				ridLabel = fmt.Sprintf("#%d", event.RID)
			}
			fmt.Fprintf(&builder, `<tr><td class="mono">%s</td><td class="mono">%s</td><td>%s</td><td class="mono">%s</td></tr>`,
				event.At.Format("15:04:05"), ridLabel, htmlEscape(event.Kind), htmlEscape(event.Detail))
		}
		builder.WriteString(`</tbody></table>`)
	}
	builder.WriteString(`</div>
</div>`)

	builder.WriteString(`<div class="tabpanel` + tabActive(activeTab, "tab-about") + `" id="tab-about">
<div class="card"><h2>当前生效配置</h2><dl>`)
	if len(cfg.upstreams) == 0 {
		builder.WriteString(`<dt>上游</dt><dd>未勾选任何网关服务 —— 插件不会接管任何请求</dd>`)
	}
	for _, upstream := range cfg.upstreams {
		builder.WriteString(`<dt>上游 ` + htmlEscape(upstream.label()) + `<br><span style="color:var(--faint);font-size:11px">网关服务勾选</span></dt><dd class="mono">` +
			`首字: ` + fmt.Sprint(upstream.firstByteOr(cfg.firstByte)/time.Millisecond) + `ms<br>模型: ` + htmlEscape(modelsSummary(upstream.Models)) + `</dd>`)
	}
	builder.WriteString(`
<dt>插件启用</dt><dd>` + boolLabel(routeEnabled.Load()) + `</dd>
<dt>设置文件</dt><dd class="mono">` + htmlEscape(settingsOnFile) + `</dd>
<dt>网关配置</dt><dd class="mono">` + htmlEscape(configFilePath()) + `</dd>
<dt>插件版本</dt><dd class="mono">` + htmlEscape(pluginVersion) + `</dd>
</dl></div>`)

	builder.WriteString(`<div class="card"><h2>支持</h2><dl>
<dt>协议</dt><dd>OpenAI 兼容的 <code>POST {base_url}/chat/completions</code>（含流式 SSE）</dd>
<dt>凭据</dt><dd>插件本身不保存任何 base_url 或 API Key —— 全部实时取自网关配置里被勾选的服务，网关改了这里自动跟着改</dd>
<dt>接管方式</dt><dd>在「接管模型」勾选 服务::模型；勾选行同时覆盖别名与上游模型名两个客户端名（如 deepseek-v4.1 与 deepseek-v4.1-flash）</dd>
<dt>相关接口</dt><dd class="mono">GET /v0/resource/plugins/` + pluginID + `/state<br>GET /v0/resource/plugins/` + pluginID + `/log</dd>
</dl>
</div>
</div>`)

	builder.WriteString(`<script>
(function(){
  var KEY='ttft-retry-theme';
  var seg=document.getElementById('theme-seg');
  if(!seg){return;}
  function saved(){try{return localStorage.getItem(KEY)||'auto';}catch(e){return 'auto';}}
  function paint(){var v=saved();[].forEach.call(seg.children,function(b){b.classList.toggle('on',b.getAttribute('data-v')===v);});}
  function lightNow(){
    try{if(matchMedia&&matchMedia('(prefers-color-scheme: light)').matches)return true;}catch(e){}
    try{
      if(window.parent&&window.parent!==window){
        var c=getComputedStyle(window.parent.document.documentElement).backgroundColor;
        var m=c.match(/(\d+)[^\d]+(\d+)[^\d]+(\d+)/);
        if(m){return (0.299*+m[1]+0.587*+m[2]+0.711*+m[3])>160;}
      }
    }catch(e){}
    return false;
  }
  seg.addEventListener('click',function(ev){
    var b=ev.target.closest?ev.target.closest('button'):null;
    if(!b){return;}
    var v=b.getAttribute('data-v');
    try{localStorage.setItem(KEY,v);}catch(e){}
    document.documentElement.classList.toggle('light',v==='light'||(v==='auto'&&lightNow()));
    paint();
  });
  try{
    var mq=matchMedia('(prefers-color-scheme: light)');
    var on=function(){if(saved()==='auto')document.documentElement.classList.toggle('light',mq.matches);};
    if(mq.addEventListener){mq.addEventListener('change',on);}else if(mq.addListener){mq.addListener(on);}
  }catch(e){}
  paint();
})();
(function(){
  var tabs=[].slice.call(document.querySelectorAll('.tab'));
  var panels=[].slice.call(document.querySelectorAll('.tabpanel'));
  function activate(id){
    tabs.forEach(function(b){b.classList.toggle('active',b.getAttribute('data-tab')===id);});
    panels.forEach(function(p){p.classList.toggle('active',p.id===id);});
    try{history.replaceState(null,'','#'+id);}catch(e){}
  }
  tabs.forEach(function(b){b.addEventListener('click',function(){activate(b.getAttribute('data-tab'));});});
  var h=(location.hash||'').replace('#','');
  if(h&&document.getElementById(h)){activate(h);}
})();
(function(){
  var form=document.getElementById('f');
  (function(){
    var nav=document.getElementById('svc-nav');
    var panelsBox=document.getElementById('svc-panels');
    if(!nav||!panelsBox){return;}
    nav.addEventListener('click',function(ev){
      var tab=ev.target.closest('.svc-tab');
      if(!tab){return;}
      [].slice.call(nav.querySelectorAll('.svc-tab')).forEach(function(t){t.classList.toggle('active',t===tab);});
      [].slice.call(panelsBox.querySelectorAll('.svc-panel')).forEach(function(p){p.classList.toggle('active',p.id===tab.getAttribute('data-target'));});
    });
    var chipsBox=document.getElementById('picks-chips');
    function refreshPicks(){
      [].slice.call(panelsBox.querySelectorAll('.svc-panel')).forEach(function(p){
        var n=p.querySelectorAll('.svc-pick:checked').length;
        var tab=nav.querySelector('[data-target="'+p.id+'"] .cnt');
        if(tab){tab.textContent=n;}
      });
      var checked=[].slice.call(panelsBox.querySelectorAll('.svc-pick:checked'));
      chipsBox.innerHTML='';
      if(!checked.length){
        var none=document.createElement('span');
        none.className='hint';
        none.style.margin='0';
        none.textContent='（无）';
        chipsBox.appendChild(none);
        return;
      }
      checked.forEach(function(box){
        var parts=box.value.split('::');
        var chip=document.createElement('span');
        chip.className='chip js';
        chip.appendChild(document.createTextNode(parts[0]+' · '+parts[1]));
        var x=document.createElement('b');
        x.textContent='×';
        chip.appendChild(x);
        chip.addEventListener('click',function(){box.checked=false;refreshPicks();});
        chipsBox.appendChild(chip);
      });
    }
    panelsBox.addEventListener('change',function(ev){
      if(ev.target&&ev.target.classList&&ev.target.classList.contains('svc-pick')){refreshPicks();}
    });
    refreshPicks();
  })();
  var PRESETS={
    conservative:{label:'保守：首字等 30s，最多 2 次尝试，尽量不丢弃请求。适合长文本、可接受等待的场景。',
      first_byte_ms:30000,max_attempts:2,total_ms:120000,commit_after_ms:3000,keepalive_ms:8000},
    balanced:{label:'均衡（推荐）：首字等 15-20s，最多 3 次尝试，兼顾延迟与成功率。',
      first_byte_ms:15000,max_attempts:3,total_ms:80000,commit_after_ms:2500,keepalive_ms:5000},
    aggressive:{label:'激进：首字 8s 没来就丢弃重发，最多 4 次尝试。适合交互式短请求，最坏情况更早报错。',
      first_byte_ms:8000,max_attempts:4,total_ms:60000,commit_after_ms:2000,keepalive_ms:3000}
  };
  var FIELDS=['first_byte_ms','max_attempts','total_ms','commit_after_ms','keepalive_ms'];
  var forcedCustom=false;
  function presetButtons(){return [].slice.call(document.querySelectorAll('.preset'));}
  function detectPreset(){
    for(var key in PRESETS){
      if(!Object.prototype.hasOwnProperty.call(PRESETS,key)){continue;}
      var p=PRESETS[key],same=true;
      FIELDS.forEach(function(f){ if(String(form.elements[f].value)!==String(p[f])){same=false;} });
      if(same){return key;}
    }
    return 'custom';
  }
  function syncPresetUI(){
    var active=forcedCustom?'custom':detectPreset();
    presetButtons().forEach(function(b){b.classList.toggle('active',b.getAttribute('data-preset')===active);});
    var sum=document.getElementById('preset-sum');
    if(!sum){return;}
    if(active==='custom'){
      sum.textContent='自定义：手动调整下面任意数值（不会被预设覆盖）。';
    }else{
      sum.textContent=PRESETS[active].label;
    }
  }
  presetButtons().forEach(function(btn){
    btn.addEventListener('click',function(){
      var key=btn.getAttribute('data-preset');
      if(key==='custom'){
        forcedCustom=true;
        syncPresetUI();
        var first=form.elements['first_byte_ms'];
        if(first&&first.focus){first.focus();}
        return;
      }
      var p=PRESETS[key];
      if(!p){return;}
      forcedCustom=false;
      FIELDS.forEach(function(f){form.elements[f].value=p[f];});
      syncPresetUI();
    });
  });
  FIELDS.forEach(function(f){
    var el=form.elements[f];
    if(el){el.addEventListener('input',function(){forcedCustom=true;syncPresetUI();});}
  });
  syncPresetUI();
  form.addEventListener('submit',function(ev){
    var debugEl=document.getElementById('debug');
    var picks=[].slice.call(document.querySelectorAll('.svc-pick:checked')).map(function(el){return el.value;});
    var payload={
      first_byte_ms:parseInt(form.elements['first_byte_ms'].value||'0',10)||0,
      max_attempts:parseInt(form.elements['max_attempts'].value||'0',10)||0,
      total_ms:parseInt(form.elements['total_ms'].value||'0',10)||0,
      commit_after_ms:parseInt(form.elements['commit_after_ms'].value||'0',10)||0,
      keepalive_ms:parseInt(form.elements['keepalive_ms'].value||'0',10)||0,
      debug:(debugEl&&debugEl.checked)||false,
      picks:picks
    };
    var json=JSON.stringify(payload);
    document.getElementById('cfg').value=json;
    if(json.length>6000){
      alert('配置过大（'+json.length+' 字符），请精简模型列表后再保存。');
      ev.preventDefault();
    }
  });
})();
</script>`)

	builder.WriteString(`</div></body></html>`)
	return builder.String()
}

// renderServicesCard lists the OpenAI-compatible services the gateway already
// has configured (read live from config.yaml) in a two-pane picker: service
// names on the left, that service's model checkboxes on the right, plus a
// summary of the currently checked picks on top. Checking a box makes the
// plugin take that model over using the service's own base URL, key and
// headers - no retyping, and gateway edits are picked up on the next reload.
func renderServicesCard(cfg pluginConfig) string {
	services := parseCompatServices()
	var builder strings.Builder
	builder.WriteString(`<div class="card"><h2>从网关服务接管</h2>`)
	if len(services) == 0 {
		builder.WriteString(`<div class="sub" style="margin:0 0 4px">没有读取到网关服务（config.yaml 的 openai-compatibility 段为空或不可读）—— 插件不会接管任何请求。</div>`)
		builder.WriteString(`</div>`)
		return builder.String()
	}
	pickSet := map[string]bool{}
	for _, pick := range cfg.picks {
		pickSet[strings.ToLower(strings.TrimSpace(pick))] = true
	}

	// Pre-compute per-service pick counts and pick the panel shown by default:
	// the first service that already has a checked model, else the first one.
	counts := make([]int, len(services))
	active := 0
	foundActive := false
	for idx, service := range services {
		for _, model := range service.Models {
			if pickSet[strings.ToLower(service.Name+pickSeparator+model.clientName())] {
				counts[idx]++
				if !foundActive {
					active = idx
					foundActive = true
				}
			}
		}
	}

	builder.WriteString(`<div class="picks-bar"><span>已勾选：</span><span id="picks-chips">`)
	chipCount := 0
	for _, service := range services {
		for _, model := range service.Models {
			client := model.clientName()
			if !pickSet[strings.ToLower(service.Name+pickSeparator+client)] {
				continue
			}
			chipCount++
			fmt.Fprintf(&builder, `<span class="chip">%s · %s</span>`, htmlEscape(service.Name), htmlEscape(client))
		}
	}
	if chipCount == 0 {
		builder.WriteString(`<span class="hint" style="margin:0">（无）</span>`)
	}
	builder.WriteString(`</span></div>`)

	builder.WriteString(`<div class="svc-wrap"><div class="svc-nav" id="svc-nav">`)
	for idx, service := range services {
		activeClass := ""
		if idx == active {
			activeClass = " active"
		}
		fmt.Fprintf(&builder, `<button type="button" class="svc-tab%s" data-target="svc-%d">%s<span class="cnt">%d</span></button>`,
			activeClass, idx, htmlEscape(service.Name), counts[idx])
	}
	builder.WriteString(`</div><div class="svc-panels" id="svc-panels">`)
	for idx, service := range services {
		keyHint := "无密钥"
		if strings.TrimSpace(service.APIKey) != "" {
			keyHint = "已配密钥"
		}
		activeClass := ""
		if idx == active {
			activeClass = " active"
		}
		fmt.Fprintf(&builder, `<div class="svc-panel%s" id="svc-%d"><div class="up-head"><strong>%s<span class="tag">%d 个模型</span></strong><span class="hint" style="margin:0">%s（由网关托管）</span></div>`,
			activeClass, idx, htmlEscape(service.Name), len(service.Models), keyHint)
		if len(service.Models) == 0 {
			builder.WriteString(`<div class="hint" style="margin:0">该服务没有配置模型，无法勾选。</div>`)
		} else {
			builder.WriteString(`<table><thead><tr><th style="width:64px">接管</th><th>客户端模型名</th><th>转发给上游</th><th>说明</th></tr></thead><tbody>`)
			for _, model := range service.Models {
				client := model.clientName()
				pick := service.Name + pickSeparator + client
				isPicked := pickSet[strings.ToLower(pick)]
				status := ""
				if _, _, ok := lookupUpstream(cfg, client); ok {
					status = "已接管"
				}
				fmt.Fprintf(&builder, `<tr><td><input type="checkbox" class="svc-pick" name="pick" value="%s" %s></td><td class="mono">%s</td><td class="mono">%s</td><td class="hint" style="margin:0">%s</td></tr>`,
					htmlEscape(pick), checked(isPicked), htmlEscape(client), htmlEscape(model.Name), status)
			}
			builder.WriteString(`</tbody></table>`)
		}
		builder.WriteString(`</div>`)
	}
	builder.WriteString(`</div></div>`)
	builder.WriteString(`<noscript><style>.svc-nav{display:none}.svc-panel{display:block}</style></noscript>`)
	builder.WriteString(`<div class="hint">勾选即由本插件直连该服务做首字超时重试（实时沿用它的 base_url / API Key / 请求头，插件本身不保存任何凭据）。网关里改了该服务的配置，插件热重载后自动跟上；服务被删掉时对应勾选会失效并在日志里提示。点顶部「已勾选」标签上的 × 可移除对应勾选，改完点「保存并立即生效」。</div>`)
	builder.WriteString(`</div>`)
	return builder.String()
}

func modelsSummary(models map[string]string) string {
	if len(models) == 0 {
		return "（未接管任何模型）"
	}
	keys := make([]string, 0, len(models))
	for key := range models {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+" → "+models[key])
	}
	return strings.Join(parts, "；")
}

func tabActive(active, id string) string {
	if active == id {
		return " active"
	}
	return ""
}

func boolLabel(value bool) string {
	if value {
		return "是"
	}
	return "否"
}

func checked(value bool) string {
	if value {
		return "checked"
	}
	return ""
}

func htmlEscape(value string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&#39;",
	)
	return replacer.Replace(value)
}

// ---------------------------------------------------------------------------
// upstream usage -> cost mapping
//
// The gateway has no price table: it only reports a cost when the upstream
// response itself carries one. Providers that bill through a private key (for
// example OpenCode Go's usage.opencode.allowance) would therefore show no cost
// at all, so the plugin copies whatever cost-like field it finds into the
// standard usage.cost slot. The search list is deliberately generic.
// ---------------------------------------------------------------------------

var usageCostPaths = [][]string{
	{"cost"},
	{"total_cost"},
	{"cost_usd"},
	{"cost_details", "total_cost"},
	{"cost_details", "cost"},
	{"cost_details", "upstream_inference_cost"},
	{"opencode", "allowance"},
}

// mapUsageCost copies the first cost-like field found in the usage object into
// usage.cost and reports whether it changed anything.
func mapUsageCost(usage map[string]json.RawMessage) bool {
	if existing, ok := usage["cost"]; ok && len(bytes.TrimSpace(existing)) > 0 && string(bytes.TrimSpace(existing)) != "0" {
		return false
	}
	for _, path := range usageCostPaths {
		if value, ok := lookupUsagePath(usage, path); ok {
			usage["cost"] = value
			return true
		}
	}
	return false
}

func lookupUsagePath(usage map[string]json.RawMessage, path []string) (json.RawMessage, bool) {
	current := usage
	for depth, key := range path {
		raw, ok := current[key]
		if !ok || len(bytes.TrimSpace(raw)) == 0 {
			return nil, false
		}
		if depth == len(path)-1 {
			return raw, true
		}
		var nested map[string]json.RawMessage
		if errUnmarshal := json.Unmarshal(raw, &nested); errUnmarshal != nil {
			return nil, false
		}
		current = nested
	}
	return nil, false
}

// rewriteSSEUsageLine injects usage.cost into a single SSE data line. It returns
// the original slice untouched when the line carries no usage object.
func rewriteSSEUsageLine(line []byte) []byte {
	if !isSSEDataLine(line) || !bytes.Contains(line, []byte(`"usage"`)) {
		return line
	}
	idxData := bytes.Index(line, []byte("data:"))
	if idxData < 0 {
		return line
	}
	prefix := line[:idxData+len("data:")]
	rest := line[idxData+len("data:"):]
	body := bytes.TrimRight(rest, "\r\n")
	trailing := rest[len(body):]
	payload := bytes.TrimSpace(body)
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return line
	}

	var doc map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(payload, &doc); errUnmarshal != nil {
		return line
	}
	usageRaw, hasUsage := doc["usage"]
	if !hasUsage {
		return line
	}
	var usage map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(usageRaw, &usage); errUnmarshal != nil {
		return line
	}
	if !mapUsageCost(usage) {
		return line
	}
	newUsage, errMarshal := json.Marshal(usage)
	if errMarshal != nil {
		return line
	}
	doc["usage"] = newUsage
	newDoc, errMarshal := json.Marshal(doc)
	if errMarshal != nil {
		return line
	}
	result := make([]byte, 0, len(prefix)+1+len(newDoc)+len(trailing)+1)
	result = append(result, prefix...)
	result = append(result, ' ')
	result = append(result, newDoc...)
	if len(trailing) == 0 {
		trailing = []byte("\n")
	}
	result = append(result, trailing...)
	return result
}

// rewriteJSONUsageCost injects usage.cost into a complete non-streaming body.
func rewriteJSONUsageCost(payload []byte) []byte {
	if !bytes.Contains(payload, []byte(`"usage"`)) {
		return payload
	}
	var doc map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(payload, &doc); errUnmarshal != nil {
		return payload
	}
	usageRaw, hasUsage := doc["usage"]
	if !hasUsage {
		return payload
	}
	var usage map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(usageRaw, &usage); errUnmarshal != nil {
		return payload
	}
	if !mapUsageCost(usage) {
		return payload
	}
	newUsage, errMarshal := json.Marshal(usage)
	if errMarshal != nil {
		return payload
	}
	doc["usage"] = newUsage
	newDoc, errMarshal := json.Marshal(doc)
	if errMarshal != nil {
		return payload
	}
	return newDoc
}

// settingsValueOrZero is used by tests and diagnostics to read a settings key.
func settingsValueOrZero(settings *uiSettings, key string) int {
	if settings == nil {
		return 0
	}
	switch key {
	case "first_byte_ms":
		return settings.FirstByteMS
	case "max_attempts":
		return settings.MaxAttempts
	case "total_ms":
		return settings.TotalMS
	}
	if parsed, errParse := strconv.Atoi(key); errParse == nil {
		return parsed
	}
	return 0
}
