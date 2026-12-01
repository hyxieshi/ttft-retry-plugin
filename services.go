package main

// ---------------------------------------------------------------------------
// gateway service picker
//
// The console page can list the OpenAI-compatible services the operator already
// configured in the gateway config.yaml (the openai-compatibility block under
// the api-keys section) and let them take one over for first-byte retry with a
// single checkbox, instead of re-typing base URL / key / headers by hand.
//
// The file is re-read on every page render and every settings apply, so a
// service edited in the gateway panel is picked up on the next reload without
// touching the plugin. Only the pick itself ("service::client-model") is
// persisted; the connection details are always resolved from the live file at
// runtime, which also means a deleted service simply stops being resolvable
// (logged as a note) rather than leaving a stale endpoint behind.
// ---------------------------------------------------------------------------

import (
	"os"
	"sort"
	"strings"
)

// pickSeparator joins a service name and a client model name in a pick value.
const pickSeparator = "::"

type compatModel struct {
	Name  string
	Alias string
}

// clientName is the model name requesters use for this entry: the alias when
// the gateway defines one, otherwise the upstream name itself.
func (m compatModel) clientName() string {
	if strings.TrimSpace(m.Alias) != "" {
		return m.Alias
	}
	return m.Name
}

type compatService struct {
	Name     string
	BaseURL  string
	APIKey   string
	Headers  map[string]string
	Models   []compatModel
	Disabled bool
}

// yamlField splits "key: value" and reports the trimmed key, the value with
// surrounding quotes removed, and whether the line had a key at all.
func yamlField(line string) (string, string, bool) {
	idx := strings.Index(line, ":")
	if idx < 0 {
		return "", "", false
	}
	key := strings.TrimSpace(line[:idx])
	value := strings.TrimSpace(line[idx+1:])
	value = strings.Trim(value, `"'`)
	// A trailing inline comment is only safe to cut when the value was not
	// quoted; quoted values may legitimately contain '#'.
	if !strings.HasPrefix(strings.TrimSpace(line[idx+1:]), `"`) && !strings.HasPrefix(strings.TrimSpace(line[idx+1:]), `'`) {
		if hash := strings.Index(value, " #"); hash >= 0 {
			value = strings.TrimSpace(value[:hash])
		}
	}
	return key, value, true
}

// parseCompatServices extracts the openai-compatibility services from the live
// gateway config.yaml. It is a deliberately small indentation-based reader: the
// file is machine-written by the gateway GUI, so the shape is stable, and the
// parser only needs to be tolerant about the block's nesting level and the
// dash/underscore spelling of a few keys. Disabled services are skipped.
func parseCompatServices() []compatService {
	raw, errRead := os.ReadFile(configFilePath())
	if errRead != nil {
		return nil
	}
	var (
		services    []compatService
		blockIndent = -1
		itemIndent  = -1 // indent of the "- base-url:" lines
		cur         *compatService
		section     string // "", "headers", "keys", "models"
		inKeyEntry  bool
		keyAPI      string
		curModel    *compatModel
	)

	flushKey := func() {
		if cur != nil && inKeyEntry && cur.APIKey == "" && keyAPI != "" {
			cur.APIKey = keyAPI
		}
		inKeyEntry = false
		keyAPI = ""
	}
	flushModel := func() {
		if cur != nil && curModel != nil && curModel.Name != "" {
			cur.Models = append(cur.Models, *curModel)
		}
		curModel = nil
	}
	flushService := func() {
		flushModel()
		flushKey()
		if cur != nil {
			services = append(services, *cur)
			cur = nil
		}
		section = ""
	}
	applyServiceField := func(rest string) {
		key, value, ok := yamlField(rest)
		if !ok || cur == nil {
			return
		}
		switch strings.ToLower(key) {
		case "base-url", "base_url":
			cur.BaseURL = value
		case "name":
			cur.Name = value
		case "disabled":
			cur.Disabled = strings.EqualFold(value, "true")
		case "api-key", "api_key":
			if cur.APIKey == "" {
				cur.APIKey = value
			}
		case "headers":
			section = "headers"
			return
		case "keys":
			section = "keys"
			flushKey()
			return
		case "models":
			section = "models"
			flushModel()
			return
		default:
			// Any other field ends an open map section.
			if section == "headers" {
				section = ""
			}
		}
		if section == "headers" {
			section = ""
		}
	}
	applyKeyEntryField := func(rest string) {
		key, value, ok := yamlField(rest)
		if !ok {
			return
		}
		if strings.EqualFold(key, "api-key") || strings.EqualFold(key, "api_key") {
			if keyAPI == "" {
				keyAPI = value
			}
		}
	}
	applyModelEntryField := func(rest string) {
		if curModel == nil {
			return
		}
		key, value, ok := yamlField(rest)
		if !ok {
			// "- \"model-name\"" style: the whole entry is the name.
			curModel.Name = strings.Trim(rest, `"'`)
			return
		}
		switch strings.ToLower(key) {
		case "name":
			curModel.Name = value
		case "alias":
			curModel.Alias = value
		}
	}

	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if blockIndent < 0 {
			trimmed := strings.TrimLeft(line, " \t")
			if strings.HasPrefix(trimmed, "#") {
				continue
			}
			if trimmed == "openai-compatibility:" || strings.HasPrefix(trimmed, "openai-compatibility: ") || strings.HasPrefix(trimmed, "openai-compatibility:[]") {
				blockIndent = len(line) - len(trimmed)
			}
			continue
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(trimmed)
		rel := indent - blockIndent
		if rel <= 0 {
			// A sibling key at or above the block level ends it.
			break
		}
		if itemIndent < 0 && strings.HasPrefix(trimmed, "-") {
			itemIndent = indent
		}
		isItem := strings.HasPrefix(trimmed, "- ") || trimmed == "-"
		body := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
		// The gateway GUI writes nested sequences with the dash deeper than
		// the parent field, e.g. service items at itemIndent, their fields at
		// +2, keys/models list dashes at +4 and those entries' fields at +6.
		switch {
		case itemIndent >= 0 && indent == itemIndent && isItem:
			flushService()
			cur = &compatService{Headers: map[string]string{}}
			section = ""
			applyServiceField(body)
		case itemIndent >= 0 && isItem && indent > itemIndent:
			// Sub-list item under keys: or models:.
			switch section {
			case "keys":
				flushKey()
				inKeyEntry = true
				applyKeyEntryField(body)
			case "models":
				flushModel()
				curModel = &compatModel{}
				applyModelEntryField(body)
			}
		case itemIndent >= 0 && indent == itemIndent+2:
			applyServiceField(body)
		case itemIndent >= 0 && indent >= itemIndent+4:
			switch section {
			case "headers":
				key, value, ok := yamlField(body)
				if ok && cur != nil && key != "" {
					cur.Headers[key] = value
				}
			case "keys":
				applyKeyEntryField(body)
			case "models":
				applyModelEntryField(body)
			}
		}
	}
	if blockIndent >= 0 {
		flushService()
	}

	out := make([]compatService, 0, len(services))
	for _, service := range services {
		if service.Disabled || strings.TrimSpace(service.BaseURL) == "" {
			continue
		}
		if strings.TrimSpace(service.Name) == "" {
			service.Name = service.BaseURL
		}
		out = append(out, service)
	}
	return out
}

// splitPick separates a "service::client-model" pick value.
func splitPick(pick string) (string, string, bool) {
	idx := strings.Index(pick, pickSeparator)
	if idx <= 0 || idx+len(pickSeparator) >= len(pick) {
		return "", "", false
	}
	return strings.TrimSpace(pick[:idx]), strings.TrimSpace(pick[idx+len(pickSeparator):]), true
}

// upstreamsFromPicks resolves the persisted picks against the live gateway
// config. Picks for the same service collapse into one synthesized upstream.
// Unresolvable picks are returned as human-readable notes instead of errors:
// the remaining picks still work.
func upstreamsFromPicks(picks []string) ([]upstreamConfig, []string) {
	if len(picks) == 0 {
		return nil, nil
	}
	services := parseCompatServices()
	byName := map[string]*compatService{}
	for idx := range services {
		key := strings.ToLower(strings.TrimSpace(services[idx].Name))
		if _, exists := byName[key]; !exists {
			byName[key] = &services[idx]
		}
	}

	grouped := map[string]*upstreamConfig{}
	order := []string{}
	var notes []string
	seenPick := map[string]bool{}

	for _, rawPick := range picks {
		pick := strings.TrimSpace(rawPick)
		if pick == "" || seenPick[pick] {
			continue
		}
		seenPick[pick] = true
		svcName, clientModel, ok := splitPick(pick)
		if !ok {
			notes = append(notes, "勾选值格式无法识别: "+pick)
			continue
		}
		service := byName[strings.ToLower(svcName)]
		if service == nil {
			notes = append(notes, "网关里已找不到服务「"+svcName+"」，勾选 "+clientModel+" 未生效")
			continue
		}
		var matched *compatModel
		for idx := range service.Models {
			candidate := &service.Models[idx]
			if strings.EqualFold(candidate.clientName(), clientModel) || strings.EqualFold(candidate.Name, clientModel) {
				matched = candidate
				break
			}
		}
		if matched == nil {
			notes = append(notes, "服务「"+svcName+"」里已没有模型 "+clientModel+"，该勾选未生效")
			continue
		}
		groupKey := strings.ToLower(svcName)
		upstream := grouped[groupKey]
		if upstream == nil {
			synthesized := newUpstream(service.Name)
			synthesized.BaseURL = service.BaseURL
			synthesized.APIKey = service.APIKey
			for key, value := range service.Headers {
				synthesized.Headers[key] = value
			}
			synthesized.fromService = true
			upstream = &synthesized
			grouped[groupKey] = upstream
			order = append(order, groupKey)
		}
		upstream.Models[strings.ToLower(matched.clientName())] = matched.Name
		if matched.Alias != "" {
			// The gateway also answers when the raw upstream name is requested;
			// mirror that so both spellings keep working under the plugin.
			upstream.Models[strings.ToLower(matched.Name)] = matched.Name
		}
	}

	out := make([]upstreamConfig, 0, len(order))
	for _, key := range order {
		out = append(out, *grouped[key])
	}
	return out, notes
}

// mergeUpstreams puts the synthesized (checkbox) upstreams first so they win
// the exact-name lookup, then keeps manual upstreams for the model keys the
// picks do not already cover.
func mergeUpstreams(manual, synthesized []upstreamConfig) []upstreamConfig {
	if len(synthesized) == 0 {
		return manual
	}
	covered := map[string]bool{}
	for _, upstream := range synthesized {
		for model := range upstream.Models {
			covered[model] = true
		}
	}
	merged := make([]upstreamConfig, 0, len(synthesized)+len(manual))
	merged = append(merged, synthesized...)
	for _, upstream := range manual {
		filtered := newUpstream(upstream.label())
		filtered.BaseURL = upstream.BaseURL
		filtered.APIKey = upstream.APIKey
		filtered.FirstByte = upstream.FirstByte
		filtered.Insecure = upstream.Insecure
		for key, value := range upstream.Headers {
			filtered.Headers[key] = value
		}
		for key, value := range upstream.Models {
			if !covered[key] {
				filtered.Models[key] = value
			}
		}
		if len(filtered.Models) > 0 {
			merged = append(merged, filtered)
		}
	}
	return merged
}

// picksSummary renders the pick list for the plugin log.
func picksSummary(picks []string) string {
	if len(picks) == 0 {
		return "none"
	}
	copied := append([]string(nil), picks...)
	sort.Strings(copied)
	return strings.Join(copied, ",")
}
