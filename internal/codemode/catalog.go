package codemode

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/gosolu/clapbot/internal/store"
	"github.com/gosolu/react"
)

// ToolExecuteName is the outer tool name exposed to the model for Code Mode.
const ToolExecuteName = "code_execute"

// Entry describes a single callable tool registered in the Code Mode catalog.
type Entry struct {
	Name           string
	Namespace      string
	Method         string
	Path           string
	Description    string
	InputSchema    json.RawMessage
	OutputSchema   json.RawMessage
	Annotations    react.ToolAnnotations
	Spec           react.ToolSpec
	Tool           react.Tool
	Pinned         bool
	StructuredJSON bool
	IsMCP          bool

	// Precomputed token maps for BM25 ranking.
	fieldTokens map[string][]string
	fieldLen    map[string]int
}

// Catalog holds all tools discoverable and callable from Code Mode scripts.
type Catalog struct {
	entries    []*Entry
	byName     map[string]*Entry
	byPath     map[string]*Entry
	byNS       map[string][]*Entry
	namespaces []string

	// Corpus stats for BM25 scoring.
	avgFieldLen map[string]float64
	docFreq     map[string]int
}

// ToolOption allows attaching extra metadata (such as MCP output schemas) to catalog tools.
type ToolOption struct {
	Tool         react.Tool
	OutputSchema json.RawMessage
	Pinned       bool
}

// NewCatalog builds a deterministic, searchable catalog from a list of react.Tools.
// Any tool named "code_execute" is excluded to prevent infinite recursion.
func NewCatalog(tools []react.Tool, pinned map[string]bool) *Catalog {
	opts := make([]ToolOption, 0, len(tools))
	for _, t := range tools {
		if t == nil {
			continue
		}
		name := t.Spec().Name
		opts = append(opts, ToolOption{
			Tool:   t,
			Pinned: pinned[name],
		})
	}
	return NewCatalogFromOptions(opts)
}

// NewCatalogFromOptions builds a deterministic catalog from ToolOptions.
func NewCatalogFromOptions(items []ToolOption) *Catalog {
	c := &Catalog{
		byName:      map[string]*Entry{},
		byPath:      map[string]*Entry{},
		byNS:        map[string][]*Entry{},
		avgFieldLen: map[string]float64{},
		docFreq:     map[string]int{},
	}

	seen := map[string]bool{}
	for _, item := range items {
		if item.Tool == nil {
			continue
		}
		spec := item.Tool.Spec()
		if spec.Name == "" || spec.Name == ToolExecuteName || seen[spec.Name] {
			continue
		}
		seen[spec.Name] = true

		ns, method, pathStr, structured, isMCP := classifyTool(spec.Name)
		entry := &Entry{
			Name:           spec.Name,
			Namespace:      ns,
			Method:         method,
			Path:           pathStr,
			Description:    spec.Description,
			InputSchema:    spec.InputSchema,
			OutputSchema:   item.OutputSchema,
			Annotations:    spec.Annotations,
			Spec:           spec,
			Tool:           item.Tool,
			Pinned:         item.Pinned,
			StructuredJSON: structured,
			IsMCP:          isMCP,
		}
		entry.fieldTokens, entry.fieldLen = tokenizeEntry(entry)
		c.entries = append(c.entries, entry)
	}

	slices.SortFunc(c.entries, func(a, b *Entry) int {
		if d := cmp.Compare(a.Path, b.Path); d != 0 {
			return d
		}
		return cmp.Compare(a.Name, b.Name)
	})

	nsSeen := map[string]bool{}
	for _, e := range c.entries {
		c.byName[e.Name] = e
		c.byPath[e.Path] = e
		c.byPath[e.Namespace+"."+e.Method] = e
		c.byNS[e.Namespace] = append(c.byNS[e.Namespace], e)
		if !nsSeen[e.Namespace] {
			nsSeen[e.Namespace] = true
			c.namespaces = append(c.namespaces, e.Namespace)
		}
	}
	slices.Sort(c.namespaces)

	// Precompute BM25 average field lengths and document frequencies.
	if n := len(c.entries); n > 0 {
		totals := map[string]int{}
		for _, e := range c.entries {
			docTerms := map[string]bool{}
			for f, toks := range e.fieldTokens {
				totals[f] += len(toks)
				for _, tok := range toks {
					docTerms[tok] = true
				}
			}
			for tok := range docTerms {
				c.docFreq[tok]++
			}
		}
		for f, tot := range totals {
			c.avgFieldLen[f] = float64(tot) / float64(n)
		}
	}

	return c
}

func classifyTool(name string) (namespace, method, pathStr string, structuredJSON, isMCP bool) {
	if strings.HasPrefix(name, "mcp__") {
		rest := strings.TrimPrefix(name, "mcp__")
		if srv, meth, ok := strings.Cut(rest, "__"); ok && srv != "" && meth != "" {
			return srv, meth, srv + "." + meth, true, true
		}
		return "mcp", rest, "mcp." + rest, true, true
	}
	switch name {
	case "read_file", "write_file", "edit_file", "list_dir", "glob", "grep", "shell":
		return "builtin", name, name, false, false
	case "activate_skill", "read_skill_file":
		return "skills", name, name, false, false
	}
	switch {
	case strings.HasPrefix(name, "memory_"):
		return "memory", name, name, false, false
	case strings.HasPrefix(name, "web_"):
		return "web", name, name, false, false
	case strings.HasPrefix(name, "twitter_"):
		return "twitter", name, name, true, false
	case strings.HasPrefix(name, "bluesky_"):
		return "bluesky", name, name, true, false
	case strings.HasPrefix(name, "schedule_"):
		return "schedule", name, name, false, false
	case strings.HasPrefix(name, "channel_"):
		return "channel", name, name, false, false
	case strings.HasPrefix(name, "subagent_"):
		return "subagent", name, name, false, false
	default:
		return "tools", name, name, false, false
	}
}

// Entries returns all catalog entries sorted deterministically.
func (c *Catalog) Entries() []*Entry {
	return slices.Clone(c.entries)
}

// Count returns the total number of catalog entries.
func (c *Catalog) Count() int {
	return len(c.entries)
}

// Namespaces returns all catalog namespaces in sorted UTF-8 order.
func (c *Catalog) Namespaces() []string {
	return slices.Clone(c.namespaces)
}

// Lookup finds an entry by exact tool name or namespace.method path.
func (c *Catalog) Lookup(nameOrPath string) (*Entry, bool) {
	if e, ok := c.byName[nameOrPath]; ok {
		return e, true
	}
	if e, ok := c.byPath[nameOrPath]; ok {
		return e, true
	}
	return nil, false
}

// NamespaceSummary renders a deterministic one-line-per-namespace catalog header
// suitable for inclusion in the code_execute tool description.
func (c *Catalog) NamespaceSummary() string {
	if len(c.namespaces) == 0 {
		return "(no tools registered)"
	}
	var lines []string
	for _, ns := range c.namespaces {
		entries := c.byNS[ns]
		sample := make([]string, 0, min(len(entries), 4))
		for i := 0; i < len(entries) && i < 4; i++ {
			sample = append(sample, entries[i].Method)
		}
		suffix := ""
		if len(entries) > 4 {
			suffix = ", ..."
		}
		lines = append(lines, fmt.Sprintf("- %s (%d): %s%s", ns, len(entries), strings.Join(sample, ", "), suffix))
	}
	return strings.Join(lines, "\n")
}

// SearchResult is a single ranked match returned by search().
type SearchResult struct {
	Path        string  `json:"path"`
	Name        string  `json:"name"`
	Namespace   string  `json:"namespace,omitempty"`
	Method      string  `json:"method,omitempty"`
	Description string  `json:"description"`
	Kind        string  `json:"kind"` // "tool" | "snippet"
	ReadOnly    bool    `json:"read_only,omitempty"`
	Destructive bool    `json:"destructive,omitempty"`
	Pinned      bool    `json:"pinned,omitempty"`
	Score       float64 `json:"score"`
}

// SearchOutput is the structured result returned by search().
type SearchOutput struct {
	Results   []SearchResult `json:"results"`
	Total     int            `json:"total"`
	Truncated bool           `json:"truncated"`
}

// Search performs field-weighted BM25 search over catalog tools and saved snippets.
func (c *Catalog) Search(query string, limit int, snippets []store.CodeModeSnippet) SearchOutput {
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	trimmed := strings.TrimSpace(query)
	qLower := strings.ToLower(trimmed)
	isAll := trimmed == "" || trimmed == "*"

	var matches []SearchResult
	if isAll {
		for _, e := range c.entries {
			matches = append(matches, SearchResult{
				Path:        e.Path,
				Name:        e.Name,
				Namespace:   e.Namespace,
				Method:      e.Method,
				Description: truncateOneLine(e.Description, 140),
				Kind:        "tool",
				ReadOnly:    e.Annotations.ReadOnly,
				Destructive: e.Annotations.Destructive,
				Pinned:      e.Pinned,
				Score:       1.0,
			})
		}
		for _, s := range snippets {
			matches = append(matches, SearchResult{
				Path:        s.Name,
				Name:        s.Name,
				Namespace:   "snippet",
				Method:      s.Name,
				Description: truncateOneLine(s.Description, 140),
				Kind:        "snippet",
				Score:       1.0,
			})
		}
	} else {
		qTokens := tokenizeText(trimmed)
		if len(qTokens) == 0 {
			return SearchOutput{Results: []SearchResult{}}
		}
		const (
			k1 = 1.2
			b  = 0.75
		)
		weights := map[string]float64{
			"name":   3.0,
			"ns":     2.0,
			"desc":   1.5,
			"schema": 1.0,
		}
		totalDocs := float64(len(c.entries) + len(snippets))
		if totalDocs < 1 {
			totalDocs = 1
		}

		// Include snippet token frequencies in DF calculation for fair ranking.
		docFreq := make(map[string]int, len(c.docFreq))
		for k, v := range c.docFreq {
			docFreq[k] = v
		}
		snipTokens := make([]map[string][]string, len(snippets))
		for i, s := range snippets {
			ft := map[string][]string{
				"name": tokenizeText(s.Name),
				"desc": tokenizeText(s.Description),
				"ns":   {"snippet"},
			}
			snipTokens[i] = ft
			seen := map[string]bool{}
			for _, toks := range ft {
				for _, tok := range toks {
					if !seen[tok] {
						seen[tok] = true
						docFreq[tok]++
					}
				}
			}
		}

		idf := func(term string) float64 {
			df := float64(docFreq[term])
			return math.Log(1.0 + (totalDocs-df+0.5)/(df+0.5))
		}

		bm25Score := func(ft map[string][]string, exactCandidates []string, desc string) float64 {
			score := 0.0
			for _, qt := range qTokens {
				termIDF := idf(qt)
				for field, w := range weights {
					toks := ft[field]
					if len(toks) == 0 {
						continue
					}
					tf := 0
					for _, t := range toks {
						if t == qt || (len(qt) >= 3 && strings.HasPrefix(t, qt)) {
							tf++
						}
					}
					if tf == 0 {
						continue
					}
					avgDL := c.avgFieldLen[field]
					if avgDL <= 0 {
						avgDL = float64(len(toks))
					}
					dl := float64(len(toks))
					num := float64(tf) * (k1 + 1.0)
					den := float64(tf) + k1*(1.0-b+b*(dl/avgDL))
					score += w * termIDF * (num / den)
				}
			}
			if score > 0 {
				for _, cand := range exactCandidates {
					cl := strings.ToLower(cand)
					if cl == qLower {
						score += 5.0
						break
					}
					if strings.HasPrefix(cl, qLower) || strings.Contains(cl, qLower) {
						score += 1.5
					}
				}
				if strings.Contains(strings.ToLower(desc), qLower) {
					score += 0.5
				}
			}
			return score
		}

		for _, e := range c.entries {
			sc := bm25Score(e.fieldTokens, []string{e.Name, e.Path, e.Method, e.Namespace}, e.Description)
			if sc > 0 {
				matches = append(matches, SearchResult{
					Path:        e.Path,
					Name:        e.Name,
					Namespace:   e.Namespace,
					Method:      e.Method,
					Description: truncateOneLine(e.Description, 140),
					Kind:        "tool",
					ReadOnly:    e.Annotations.ReadOnly,
					Destructive: e.Annotations.Destructive,
					Pinned:      e.Pinned,
					Score:       math.Round(sc*1000) / 1000,
				})
			}
		}
		for i, s := range snippets {
			sc := bm25Score(snipTokens[i], []string{s.Name}, s.Description)
			if sc > 0 {
				matches = append(matches, SearchResult{
					Path:        s.Name,
					Name:        s.Name,
					Namespace:   "snippet",
					Method:      s.Name,
					Description: truncateOneLine(s.Description, 140),
					Kind:        "snippet",
					Score:       math.Round(sc*1000) / 1000,
				})
			}
		}

		slices.SortFunc(matches, func(a, b SearchResult) int {
			if a.Score != b.Score {
				if a.Score > b.Score {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.Path, b.Path)
		})
	}

	total := len(matches)
	truncated := false
	if total > limit {
		matches = matches[:limit]
		truncated = true
	}
	if matches == nil {
		matches = []SearchResult{}
	}
	return SearchOutput{
		Results:   matches,
		Total:     total,
		Truncated: truncated,
	}
}

// DescribeOutput holds generated TypeScript declarations for a tool, namespace, or snippet.
type DescribeOutput struct {
	Target      string `json:"target"`
	Kind        string `json:"kind"` // "tool" | "namespace" | "snippet"
	Description string `json:"description"`
	Types       string `json:"types"`
}

// Describe returns focused TypeScript signatures for a tool name, namespace.method,
// namespace name, or saved snippet name.
func (c *Catalog) Describe(target string, snippets []store.CodeModeSnippet) (DescribeOutput, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return DescribeOutput{}, fmt.Errorf("describe target cannot be empty")
	}

	if e, ok := c.Lookup(t); ok {
		return DescribeOutput{
			Target:      e.Path,
			Kind:        "tool",
			Description: e.Description,
			Types:       renderToolTypeScript(e),
		}, nil
	}

	if entries, ok := c.byNS[t]; ok && len(entries) > 0 {
		return DescribeOutput{
			Target:      t,
			Kind:        "namespace",
			Description: fmt.Sprintf("Namespace %q with %d tool(s)", t, len(entries)),
			Types:       renderNamespaceTypeScript(t, entries),
		}, nil
	}

	for _, s := range snippets {
		if s.Name == t {
			var b strings.Builder
			if s.Description != "" {
				fmt.Fprintf(&b, "// %s\n", s.Description)
			}
			fmt.Fprintf(&b, "declare function runSnippet(name: %q, input?: unknown): Promise<unknown>;\n", s.Name)
			fmt.Fprintf(&b, "// Call as: await codemode.run(%q, input)\n", s.Name)
			return DescribeOutput{
				Target:      s.Name,
				Kind:        "snippet",
				Description: s.Description,
				Types:       strings.TrimSpace(b.String()),
			}, nil
		}
	}

	return DescribeOutput{}, fmt.Errorf("unknown tool, namespace, or snippet %q", t)
}

func renderToolTypeScript(e *Entry) string {
	var b strings.Builder
	var tags []string
	if e.Annotations.ReadOnly {
		tags = append(tags, "read-only")
	}
	if e.Annotations.Destructive {
		tags = append(tags, "destructive")
	}
	if e.Annotations.Sequential {
		tags = append(tags, "sequential")
	}
	tagStr := ""
	if len(tags) > 0 {
		tagStr = " [" + strings.Join(tags, ", ") + "]"
	}
	if e.Description != "" {
		fmt.Fprintf(&b, "// %s%s\n", strings.ReplaceAll(strings.TrimSpace(e.Description), "\n", " "), tagStr)
	} else if tagStr != "" {
		fmt.Fprintf(&b, "//%s\n", tagStr)
	}

	ifaceName := toPascalCase(e.Name) + "Input"
	inTS := renderSchemaInterface(ifaceName, e.InputSchema)
	retTS := "string"
	if e.StructuredJSON {
		retTS = "unknown"
	}
	if len(e.OutputSchema) > 0 {
		outTS := renderSchemaInline(e.OutputSchema, 0)
		if outTS != "" && outTS != "unknown" {
			retTS = outTS
		}
	}

	b.WriteString(inTS)
	b.WriteByte('\n')
	fmt.Fprintf(&b, "declare function %s(args?: %s): Promise<%s>;\n", e.Method, ifaceName, retTS)
	if e.Path != e.Name {
		fmt.Fprintf(&b, "// Call as: await tools.%s({ ... })  // or await tools.%s({ ... })", e.Path, e.Name)
	} else {
		fmt.Fprintf(&b, "// Call as: await tools.%s({ ... })", e.Name)
	}
	return b.String()
}

func renderNamespaceTypeScript(ns string, entries []*Entry) string {
	var b strings.Builder
	fmt.Fprintf(&b, "declare namespace %s {\n", ns)
	for _, e := range entries {
		if e.Description != "" {
			fmt.Fprintf(&b, "  /** %s */\n", truncateOneLine(e.Description, 140))
		}
		inTS := renderSchemaInline(e.InputSchema, 1)
		if inTS == "" {
			inTS = "Record<string, unknown>"
		}
		retTS := "string"
		if e.StructuredJSON {
			retTS = "unknown"
		}
		if len(e.OutputSchema) > 0 {
			if out := renderSchemaInline(e.OutputSchema, 1); out != "" && out != "unknown" {
				retTS = out
			}
		}
		fmt.Fprintf(&b, "  function %s(args?: %s): Promise<%s>;\n", e.Method, inTS, retTS)
	}
	b.WriteString("}\n")
	fmt.Fprintf(&b, "// Describe any single tool for full field docs, e.g. describe(%q)", entries[0].Path)
	return b.String()
}

func renderSchemaInterface(name string, raw json.RawMessage) string {
	var schema map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &schema) != nil {
		return fmt.Sprintf("type %s = Record<string, unknown>;", name)
	}
	props, _ := schema["properties"].(map[string]any)
	if len(props) == 0 {
		return fmt.Sprintf("type %s = Record<string, unknown>;", name)
	}
	reqSet := requiredSet(schema)
	keys := sortedKeys(props)
	var b strings.Builder
	fmt.Fprintf(&b, "interface %s {\n", name)
	for _, k := range keys {
		p, _ := props[k].(map[string]any)
		if desc, _ := p["description"].(string); strings.TrimSpace(desc) != "" {
			fmt.Fprintf(&b, "  /** %s */\n", strings.ReplaceAll(strings.TrimSpace(desc), "\n", " "))
		}
		opt := "?"
		if reqSet[k] {
			opt = ""
		}
		fmt.Fprintf(&b, "  %s%s: %s;\n", quotePropName(k), opt, renderSchemaInlineMap(p, 1))
	}
	b.WriteByte('}')
	return b.String()
}

func renderSchemaInline(raw json.RawMessage, depth int) string {
	if len(raw) == 0 {
		return "unknown"
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return "unknown"
	}
	return renderSchemaInlineMap(schema, depth)
}

func renderSchemaInlineMap(schema map[string]any, depth int) string {
	if schema == nil || depth > 4 {
		return "unknown"
	}
	if enumRaw, ok := schema["enum"].([]any); ok && len(enumRaw) > 0 {
		var parts []string
		for _, v := range enumRaw {
			b, _ := json.Marshal(v)
			parts = append(parts, string(b))
		}
		return strings.Join(parts, " | ")
	}
	if anyOf, ok := schema["anyOf"].([]any); ok && len(anyOf) > 0 {
		var parts []string
		for _, item := range anyOf {
			if m, ok := item.(map[string]any); ok {
				parts = append(parts, renderSchemaInlineMap(m, depth+1))
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, " | ")
		}
	}
	t, _ := schema["type"].(string)
	if t == "" {
		if types, ok := schema["type"].([]any); ok && len(types) > 0 {
			var parts []string
			for _, tv := range types {
				if s, ok := tv.(string); ok {
					parts = append(parts, tsPrimitive(s))
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, " | ")
			}
		}
		if _, hasProps := schema["properties"]; hasProps {
			t = "object"
		}
	}
	switch t {
	case "string":
		return "string"
	case "integer", "number":
		return "number"
	case "boolean":
		return "boolean"
	case "null":
		return "null"
	case "array":
		if items, ok := schema["items"].(map[string]any); ok {
			elem := renderSchemaInlineMap(items, depth+1)
			if strings.Contains(elem, " | ") {
				return "(" + elem + ")[]"
			}
			return elem + "[]"
		}
		return "unknown[]"
	case "object":
		props, _ := schema["properties"].(map[string]any)
		if len(props) == 0 {
			if addl, ok := schema["additionalProperties"].(map[string]any); ok {
				return "Record<string, " + renderSchemaInlineMap(addl, depth+1) + ">"
			}
			return "Record<string, unknown>"
		}
		reqSet := requiredSet(schema)
		keys := sortedKeys(props)
		var fields []string
		for _, k := range keys {
			p, _ := props[k].(map[string]any)
			opt := "?"
			if reqSet[k] {
				opt = ""
			}
			fields = append(fields, fmt.Sprintf("%s%s: %s", quotePropName(k), opt, renderSchemaInlineMap(p, depth+1)))
		}
		return "{ " + strings.Join(fields, "; ") + " }"
	default:
		return "unknown"
	}
}

func tsPrimitive(t string) string {
	switch t {
	case "integer", "number":
		return "number"
	case "string", "boolean", "null":
		return t
	default:
		return "unknown"
	}
}

func requiredSet(schema map[string]any) map[string]bool {
	out := map[string]bool{}
	if reqs, ok := schema["required"].([]any); ok {
		for _, r := range reqs {
			if s, ok := r.(string); ok {
				out[s] = true
			}
		}
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func quotePropName(k string) string {
	if k == "" {
		return `""`
	}
	for i, r := range k {
		if i == 0 {
			if !unicode.IsLetter(r) && r != '_' && r != '$' {
				return fmt.Sprintf("%q", k)
			}
		} else if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '$' {
			return fmt.Sprintf("%q", k)
		}
	}
	return k
}

func toPascalCase(s string) string {
	var b strings.Builder
	upper := true
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			upper = true
			continue
		}
		if upper {
			b.WriteRune(unicode.ToUpper(r))
			upper = false
		} else {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "Tool"
	}
	return b.String()
}

func tokenizeEntry(e *Entry) (map[string][]string, map[string]int) {
	var schemaText []string
	if len(e.InputSchema) > 0 {
		var s map[string]any
		if json.Unmarshal(e.InputSchema, &s) == nil {
			collectSchemaText(s, &schemaText, 0)
		}
	}
	ft := map[string][]string{
		"name":   tokenizeText(e.Name + " " + e.Path + " " + e.Method),
		"ns":     tokenizeText(e.Namespace),
		"desc":   tokenizeText(e.Description),
		"schema": tokenizeText(strings.Join(schemaText, " ")),
	}
	fl := make(map[string]int, len(ft))
	for k, v := range ft {
		fl[k] = len(v)
	}
	return ft, fl
}

func collectSchemaText(m map[string]any, out *[]string, depth int) {
	if m == nil || depth > 4 {
		return
	}
	if desc, ok := m["description"].(string); ok && desc != "" {
		*out = append(*out, desc)
	}
	if props, ok := m["properties"].(map[string]any); ok {
		for k, v := range props {
			*out = append(*out, k)
			if sub, ok := v.(map[string]any); ok {
				collectSchemaText(sub, out, depth+1)
			}
		}
	}
	if items, ok := m["items"].(map[string]any); ok {
		collectSchemaText(items, out, depth+1)
	}
}

func tokenizeText(s string) []string {
	if s == "" {
		return nil
	}
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	runes := []rune(s)
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if i > 0 && unicode.IsUpper(r) && cur.Len() > 0 {
			prev := runes[i-1]
			if unicode.IsLower(prev) || unicode.IsDigit(prev) {
				flush()
			} else if i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
				flush()
			}
		}
		cur.WriteRune(r)
	}
	flush()
	return tokens
}

func truncateOneLine(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}
