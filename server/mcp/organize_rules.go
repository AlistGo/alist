package mcp

import (
	"encoding/json"
	"math"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/mark3labs/mcp-go/mcp"
)

const maxRuleBytes = 1<<53 - 1

var organizeCategories = []string{"document", "image", "video", "audio", "archive", "other"}

// Only the conditions that explain the selected path enter the review. Never
// persist the other destinations or turn the request into a recurring rule.
type ruleConditions struct {
	Category       string `json:"category,omitempty"`
	Extension      string `json:"extension,omitempty"`
	NameContains   string `json:"name_contains,omitempty"`
	MinBytes       *int64 `json:"min_bytes,omitempty"`
	MaxBytes       *int64 `json:"max_bytes,omitempty"`
	ModifiedFrom   string `json:"modified_from,omitempty"`
	ModifiedBefore string `json:"modified_before,omitempty"`
}

type organizeRule struct {
	ruleConditions
	dir string
}

type ruleMatch struct {
	ruleConditions
	Number     int    `json:"number,omitempty"`
	ModifiedAt string `json:"modified_at,omitempty"`
	Candidates []int  `json:"candidates,omitempty"`
}

func organizeRulesOption() mcp.ToolOption {
	size := map[string]any{"type": "integer", "minimum": 0, "maximum": int64(maxRuleBytes)}
	date := map[string]any{"type": "string", "format": "date", "description": "UTC calendar date YYYY-MM-DD"}
	return mcp.WithArray("rules", mcp.MinItems(1), mcp.MaxItems(organizeLimit),
		mcp.Description("Each rule requires dst_dir and at least one condition. All conditions must hold. Byte bounds and modified_from are inclusive. modified_before is exclusive. Each file must match exactly one rule."),
		mcp.Items(map[string]any{
			"type": "object", "required": []string{"dst_dir"}, "minProperties": 2, "additionalProperties": false,
			"properties": map[string]any{
				"dst_dir":         map[string]any{"type": "string", "description": "Existing folder on the same mount, beginning with /"},
				"category":        map[string]any{"type": "string", "enum": organizeCategories},
				"extension":       map[string]any{"type": "string", "minLength": 1, "maxLength": 32, "description": "Final extension without a dot, case insensitive"},
				"name_contains":   map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "description": "Literal case-insensitive substring of the filename including extension"},
				"min_bytes":       size,
				"max_bytes":       size,
				"modified_from":   date,
				"modified_before": date,
			},
		}))
}

func ruleInteger(v any) (*int64, bool) {
	var n int64
	switch val := v.(type) {
	case float64:
		if val != math.Trunc(val) || val < 0 || val > maxRuleBytes {
			return nil, false
		}
		n = int64(val)
	case int:
		n = int64(val)
	case int64:
		n = val
	case json.Number:
		var err error
		n, err = val.Int64()
		if err != nil {
			return nil, false
		}
	default:
		return nil, false
	}
	return &n, n >= 0 && n <= maxRuleBytes
}

func parseOrganizeRule(row any) (organizeRule, bool) {
	var rule organizeRule
	fields, ok := row.(map[string]any)
	if !ok || len(fields) < 2 {
		return rule, false
	}
	for key, v := range fields {
		switch key {
		case "min_bytes", "max_bytes":
			n, valid := ruleInteger(v)
			if !valid {
				return rule, false
			}
			if key == "min_bytes" {
				rule.MinBytes = n
			} else {
				rule.MaxBytes = n
			}
			continue
		}
		s, ok := v.(string)
		if !ok || s == "" || !utf8.ValidString(s) || strings.TrimSpace(s) != s || strings.ContainsFunc(s, func(c rune) bool { return unicode.IsControl(c) || unicode.In(c, unicode.Cf) }) {
			return rule, false
		}
		switch key {
		case "dst_dir":
			if !safePlanPath(s) || !strings.HasPrefix(s, "/") {
				return rule, false
			}
			rule.dir = s
		case "category":
			if !slices.Contains(organizeCategories, s) {
				return rule, false
			}
			rule.Category = s
		case "extension":
			if utf8.RuneCountInString(s) > 32 || strings.ContainsAny(s, `./\:*?"<>|`) || strings.ContainsFunc(s, unicode.IsSpace) {
				return rule, false
			}
			rule.Extension = strings.ToLower(s)
		case "name_contains":
			if utf8.RuneCountInString(s) > 128 || strings.ContainsAny(s, `/\`) {
				return rule, false
			}
			rule.NameContains = s
		case "modified_from", "modified_before":
			if parsed, err := time.Parse(time.DateOnly, s); err != nil || parsed.Year() < 1 {
				return rule, false
			}
			if key == "modified_from" {
				rule.ModifiedFrom = s
			} else {
				rule.ModifiedBefore = s
			}
		default:
			return rule, false
		}
	}
	return rule, rule.dir != "" && (rule.MinBytes == nil || rule.MaxBytes == nil || *rule.MinBytes <= *rule.MaxBytes) &&
		(rule.ModifiedBefore == "" || rule.ModifiedFrom < rule.ModifiedBefore)
}

// A resolver exists only while creating a proposal. A worker never regenerates
// names or renumbers an interrupted batch.
type proposalRule func(*PlanItem, model.Obj, int) bool

func parseRuleProposal(req mcp.CallToolRequest, op string) ([]PlanItem, proposalRule, string) {
	args := req.GetArguments()
	_, monthly := args["by_month"]
	if len(args) != 2 && !(op == "organize" && monthly && len(args) == 3) {
		return nil, nil, "INVALID_RULES"
	}
	sources, err := req.RequireStringSlice("sources")
	if err != nil || len(sources) == 0 || len(sources) > organizeLimit {
		return nil, nil, "INVALID_SOURCES"
	}
	items := make([]PlanItem, len(sources))
	for i, src := range sources {
		if !safePlanPath(src) || src == "/" || !strings.HasPrefix(src, "/") {
			return nil, nil, "INVALID_PATH"
		}
		items[i].Source = src
	}
	if op == "rename" {
		rule, ok := parseRenameRule(args["rule"], len(items))
		if !ok {
			return nil, nil, "INVALID_RENAME_RULE"
		}
		return items, rule.apply, ""
	}
	rows, ok := args["rules"].([]any)
	if op != "organize" || !ok || len(rows) == 0 || len(rows) > organizeLimit {
		return nil, nil, "INVALID_RULES"
	}
	rules := make([]organizeRule, len(rows))
	for i, row := range rows {
		rule, valid := parseOrganizeRule(row)
		if !valid {
			return nil, nil, "INVALID_RULES"
		}
		rules[i] = rule
	}
	return items, func(item *PlanItem, file model.Obj, _ int) bool {
		return item.applyRules(file, rules)
	}, ""
}

func knownModification(modified time.Time) bool {
	return !modified.IsZero() && !modified.Equal(time.Unix(0, 0)) && modified.Year() >= 1 && modified.Year() <= 9999
}

// Resolve once from fresh metadata. Execution only uses the approved paths
// and object versions. Never infer a default target for an uncertain match.
func (item *PlanItem) applyRules(file model.Obj, rules []organizeRule) bool {
	name := file.GetName()
	item.Category = fileCategory(name)
	modified := file.ModTime().UTC()
	day := modified.Format(time.DateOnly)
	lowerName, ext := strings.ToLower(name), utils.Ext(name)
	var matches []int
	for i, r := range rules {
		if r.Category != "" && r.Category != item.Category ||
			r.Extension != "" && !strings.EqualFold(r.Extension, ext) ||
			r.NameContains != "" && !strings.Contains(lowerName, strings.ToLower(r.NameContains)) ||
			r.MinBytes != nil && item.Size < *r.MinBytes || r.MaxBytes != nil && item.Size > *r.MaxBytes {
			continue
		}
		if r.ModifiedFrom != "" || r.ModifiedBefore != "" {
			if !knownModification(modified) {
				item.State = "unknown_modified"
				return false
			}
			if day < r.ModifiedFrom || r.ModifiedBefore != "" && day >= r.ModifiedBefore {
				continue
			}
		}
		matches = append(matches, i+1)
	}
	switch len(matches) {
	case 0:
		item.State = "no_matching_rule"
		return false
	case 1:
		rule := rules[matches[0]-1]
		item.Target = path.Join(rule.dir, name)
		item.Rule = &ruleMatch{ruleConditions: rule.ruleConditions, Number: matches[0]}
		if rule.ModifiedFrom != "" || rule.ModifiedBefore != "" {
			item.Rule.ModifiedAt = modified.Format(time.RFC3339Nano)
		}
		return safePlanPath(item.Target)
	default:
		item.State = "ambiguous_rule"
		item.Rule = &ruleMatch{Candidates: matches}
		return false
	}
}
