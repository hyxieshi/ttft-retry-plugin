package main

import (
	"os"
	"path/filepath"
	"testing"
)

// fixtureConfig is a self-contained gateway config used by the parser tests.
// It mirrors the shape the gateway GUI writes, with placeholder values only:
// tests must never depend on, or contain, a real deployment's config.
const fixtureConfig = `port: 8317
openai-compatibility:
  - name: "acme"
    base-url: "https://acme.example/v1"
    headers:
      x-demo-session: "demo-session"
    keys:
      - api-key: "demo-key-alpha"
        weight: 1
      - api-key: "demo-key-beta"
        weight: 1
    models:
      - name: "demo-model-raw"
        alias: "demo-model"
  - name: "second"
    base-url: "https://second.example/v1"
    api-key: "demo-key-second"
    models:
      - "plain-a"
      - "plain-b"
      - "plain-c"
      - "plain-d"
      - "plain-e"
  - name: "disabled-svc"
    base-url: "https://disabled.example/v1"
    disabled: true
    models:
      - name: "disabled-model"
`

// writeFixtureConfig points the plugin at a temporary config file so the test
// does not read anything from the machine it runs on.
func writeFixtureConfig(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(path, []byte(fixtureConfig), 0o600); errWrite != nil {
		t.Fatalf("write fixture: %v", errWrite)
	}
	t.Setenv("TTFT_RETRY_CONFIG", path)
}

func TestParseCompatServices(t *testing.T) {
	writeFixtureConfig(t)

	services := parseCompatServices()
	if len(services) != 2 {
		t.Fatalf("want 2 enabled services, got %d: %+v", len(services), services)
	}
	byName := map[string]compatService{}
	for _, service := range services {
		byName[service.Name] = service
		t.Logf("service %q url=%s key=%s headers=%v models=%d", service.Name, service.BaseURL, maskSecret(service.APIKey), service.Headers, len(service.Models))
	}

	acme, ok := byName["acme"]
	if !ok {
		t.Fatalf("service acme missing")
	}
	if acme.BaseURL != "https://acme.example/v1" {
		t.Errorf("acme base_url = %q", acme.BaseURL)
	}
	if acme.APIKey != "demo-key-alpha" {
		t.Errorf("acme should take the first key, got %q", maskSecret(acme.APIKey))
	}
	if acme.Headers["x-demo-session"] != "demo-session" {
		t.Errorf("acme headers = %v", acme.Headers)
	}
	if len(acme.Models) != 1 || acme.Models[0].Alias != "demo-model" || acme.Models[0].Name != "demo-model-raw" {
		t.Errorf("acme models = %+v", acme.Models)
	}

	if _, okDisabled := byName["disabled-svc"]; okDisabled {
		t.Errorf("disabled service should be skipped")
	}

	second, ok := byName["second"]
	if !ok {
		t.Fatalf("service second missing")
	}
	if second.APIKey != "demo-key-second" {
		t.Errorf("second api key not parsed (len=%d)", len(second.APIKey))
	}
	if len(second.Models) != 5 {
		t.Errorf("second models = %+v", second.Models)
	}
	for _, model := range second.Models {
		if model.clientName() != model.Name {
			t.Errorf("bare model clientName mismatch: %+v", model)
		}
	}
}

func TestUpstreamsFromPicksAndMerge(t *testing.T) {
	writeFixtureConfig(t)
	parseCompatServices() // warm the config path resolution used by the picks

	upstreams, notes := upstreamsFromPicks([]string{"acme::demo-model"})
	if len(notes) != 0 {
		t.Fatalf("unexpected notes: %v", notes)
	}
	if len(upstreams) != 1 {
		t.Fatalf("want 1 synthesized upstream, got %d", len(upstreams))
	}
	synthesized := upstreams[0]
	if !synthesized.fromService || synthesized.Name != "acme" {
		t.Errorf("synthesized = %+v", synthesized)
	}
	if synthesized.BaseURL != "https://acme.example/v1" {
		t.Errorf("synthesized base_url = %q", synthesized.BaseURL)
	}
	if synthesized.Models["demo-model"] != "demo-model-raw" || synthesized.Models["demo-model-raw"] != "demo-model-raw" {
		t.Errorf("synthesized models = %v", synthesized.Models)
	}
	if synthesized.Headers["x-demo-session"] != "demo-session" {
		t.Errorf("synthesized headers = %v", synthesized.Headers)
	}

	// Unresolvable picks produce notes, not panics.
	_, notes = upstreamsFromPicks([]string{"nope::x", "acme::gone", "garbage"})
	if len(notes) != 3 {
		t.Fatalf("want 3 notes, got %v", notes)
	}

	// Merge: synthesized wins on key overlap, manual keeps the rest.
	manual := newUpstream("manual")
	manual.BaseURL = "https://manual.example/v1"
	manual.Models["demo-model"] = "shadowed"
	manual.Models["other-model"] = "kept"
	merged := mergeUpstreams([]upstreamConfig{manual}, upstreams)
	if len(merged) != 2 {
		t.Fatalf("merged = %d", len(merged))
	}
	cfg := pluginConfig{upstreams: merged}
	if upstream, mapped, ok := lookupUpstream(cfg, "demo-model"); !ok || !upstream.fromService || mapped != "demo-model-raw" {
		t.Errorf("synthesized must win overlap: %+v %v", upstream, mapped)
	}
	if upstream, mapped, ok := lookupUpstream(cfg, "other-model"); !ok || upstream.fromService || mapped != "kept" {
		t.Errorf("manual must keep uncovered models: %+v %v", upstream, mapped)
	}
}

func TestParseCompatServicesMissingFile(t *testing.T) {
	t.Setenv("TTFT_RETRY_CONFIG", filepath.Join(t.TempDir(), "absent.yaml"))
	if services := parseCompatServices(); len(services) != 0 {
		t.Fatalf("missing config should yield no services, got %d", len(services))
	}
}
