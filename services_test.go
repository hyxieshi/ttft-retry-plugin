package main

import (
	"os"
	"strings"
	"testing"
)

// TestParseCompatServicesAgainstRealConfig points the parser at the live
// gateway config.yaml (skipped when absent) and checks the expected services,
// then resolves a pick end-to-end.
func TestParseCompatServicesAgainstRealConfig(t *testing.T) {
	candidates := []string{
		`E:\tools\EasyCLIProxyAPI\EasyCLIProxyAPI-v0.3.59-Windows-amd64\cpa-core\config.yaml`,
	}
	var path string
	for _, candidate := range candidates {
		if _, errStat := os.Stat(candidate); errStat == nil {
			path = candidate
			break
		}
	}
	if path == "" {
		t.Skip("gateway config.yaml not present")
	}
	t.Setenv("TTFT_RETRY_CONFIG", path)

	services := parseCompatServices()
	if len(services) == 0 {
		t.Fatalf("no services parsed")
	}
	byName := map[string]compatService{}
	for _, service := range services {
		byName[service.Name] = service
		t.Logf("service %q url=%s key=%s headers=%v models=%d", service.Name, service.BaseURL, maskSecret(service.APIKey), service.Headers, len(service.Models))
	}

	zhen, ok := byName["zhen"]
	if !ok {
		t.Fatalf("service zhen missing")
	}
	if zhen.BaseURL != "https://opencode.ai/inference/go/openai/v1" {
		t.Errorf("zhen base_url = %q", zhen.BaseURL)
	}
	if !strings.HasPrefix(zhen.APIKey, "oc_sk_") {
		t.Errorf("zhen api key not parsed correctly (len=%d)", len(zhen.APIKey))
	}
	if zhen.Headers["x-opencode-session"] != "zhangzheng" {
		t.Errorf("zhen headers = %v", zhen.Headers)
	}
	if len(zhen.Models) != 1 || zhen.Models[0].Alias != "deepseek-v4.1" || zhen.Models[0].Name != "deepseek-v4.1-flash" {
		t.Errorf("zhen models = %+v", zhen.Models)
	}

	if _, ok := byName["火山"]; ok {
		t.Errorf("disabled service 火山 should be skipped")
	}
	mytoken, ok := byName["mytoken"]
	if !ok {
		t.Fatalf("service mytoken missing")
	}
	if !strings.HasPrefix(mytoken.APIKey, "sk-") {
		t.Errorf("mytoken should take the first key, got %q", maskSecret(mytoken.APIKey))
	}
	if len(mytoken.Models) != 5 {
		t.Errorf("mytoken models = %+v", mytoken.Models)
	}
	for _, model := range mytoken.Models {
		if model.clientName() != model.Name {
			t.Errorf("bare model clientName mismatch: %+v", model)
		}
	}

	upstreams, notes := upstreamsFromPicks([]string{"zhen::deepseek-v4.1"})
	if len(notes) != 0 {
		t.Fatalf("unexpected notes: %v", notes)
	}
	if len(upstreams) != 1 {
		t.Fatalf("want 1 synthesized upstream, got %d", len(upstreams))
	}
	synthesized := upstreams[0]
	if !synthesized.fromService || synthesized.Name != "zhen" {
		t.Errorf("synthesized = %+v", synthesized)
	}
	if synthesized.Models["deepseek-v4.1"] != "deepseek-v4.1-flash" || synthesized.Models["deepseek-v4.1-flash"] != "deepseek-v4.1-flash" {
		t.Errorf("synthesized models = %v", synthesized.Models)
	}
	if synthesized.Headers["x-opencode-session"] != "zhangzheng" {
		t.Errorf("synthesized headers = %v", synthesized.Headers)
	}

	// Unresolvable picks produce notes, not panics.
	_, notes = upstreamsFromPicks([]string{"nope::x", "zhen::gone", "garbage"})
	if len(notes) != 3 {
		t.Fatalf("want 3 notes, got %v", notes)
	}

	// Merge: synthesized wins on key overlap, manual keeps the rest.
	manual := newUpstream("manual")
	manual.BaseURL = "https://example.invalid"
	manual.Models["deepseek-v4.1"] = "shadowed"
	manual.Models["other-model"] = "kept"
	merged := mergeUpstreams([]upstreamConfig{manual}, upstreams)
	if len(merged) != 2 {
		t.Fatalf("merged = %d", len(merged))
	}
	cfg := pluginConfig{upstreams: merged}
	if upstream, mapped, ok := lookupUpstream(cfg, "deepseek-v4.1"); !ok || !upstream.fromService || mapped != "deepseek-v4.1-flash" {
		t.Errorf("synthesized must win overlap: %+v %v", upstream, mapped)
	}
	if upstream, mapped, ok := lookupUpstream(cfg, "other-model"); !ok || upstream.fromService || mapped != "kept" {
		t.Errorf("manual must keep uncovered models: %+v %v", upstream, mapped)
	}
}
