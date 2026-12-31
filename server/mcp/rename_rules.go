package mcp

import (
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/mark3labs/mcp-go/mcp"
)

const maxSequence = 999999999

// The normalized template contains the literal prefix and suffix. Rendered
// values are recorded alongside the fixed target for the owner's review.
type renameMatch struct {
	Template     string `json:"template"`
	Find         string `json:"find,omitempty"`
	Replace      string `json:"replace,omitempty"`
	Replacements int    `json:"replacements,omitempty"`
	Sequence     string `json:"sequence,omitempty"`
	Date         string `json:"date,omitempty"`
}

type renameRule struct {
	template, find, replace, dateLayout string
	start, width                        int
}

func renameRuleOption() mcp.ToolOption {
	text := func(description string, minimum int) map[string]any {
		return map[string]any{"type": "string", "description": description, "minLength": minimum, "maxLength": 128}
	}
	return mcp.WithObject("rule", mcp.MinProperties(1), mcp.AdditionalProperties(false),
		mcp.Description("Combine a literal replacement, prefix, suffix and template. Example: template={date}_{seq}_{name}, start=1, width=3. The extension is appended automatically."),
		mcp.Properties(map[string]any{
			"find":        text("Case-sensitive literal in the stem. Must occur in every filename. Requires replace.", 1),
			"replace":     text("Replace all matches. Empty string removes the matched text.", 0),
			"prefix":      text("Literal before the template, without braces.", 1),
			"suffix":      text("Literal after the template and before the extension, without braces.", 1),
			"template":    text("Use {name} for the stem after replacement, {seq} for a number and {date} for the UTC modification date. Each token may occur once. Default {name}.", 1),
			"start":       map[string]any{"type": "integer", "minimum": 0, "maximum": maxSequence, "description": "Only with {seq}. First number in sources order. Default 1."},
			"width":       map[string]any{"type": "integer", "minimum": 1, "maximum": 9, "description": "Only with {seq}. Minimum digits, padded with zeros. Default 2."},
			"date_format": map[string]any{"type": "string", "enum": []string{"YYYY-MM-DD", "YYYYMMDD", "YYYYMMDD_HHmmss"}, "description": "Format for {date}. Default YYYY-MM-DD."},
		}))
}

func parseRenameRule(raw any, count int) (renameRule, bool) {
	r := renameRule{template: "{name}", start: 1, width: 2}
	fields, ok := raw.(map[string]any)
	if !ok || len(fields) == 0 {
		return r, false
	}
	var prefix, suffix string
	for key, v := range fields {
		if key == "start" || key == "width" {
			n, valid := ruleInteger(v)
			if !valid || *n > maxSequence {
				return r, false
			}
			if key == "start" {
				r.start = int(*n)
			} else {
				r.width = int(*n)
			}
			continue
		}
		s, ok := v.(string)
		if !ok || s == "" && key != "replace" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > 128 ||
			strings.ContainsAny(s, `/\:*?"<>|`) || strings.ContainsFunc(s, func(c rune) bool { return unicode.IsControl(c) || unicode.In(c, unicode.Cf) }) {
			return r, false
		}
		switch key {
		case "find":
			r.find = s
		case "replace":
			r.replace = s
		case "prefix":
			prefix = s
		case "suffix":
			suffix = s
		case "template":
			r.template = s
		case "date_format":
			switch s {
			case "YYYY-MM-DD":
				r.dateLayout = "2006-01-02"
			case "YYYYMMDD":
				r.dateLayout = "20060102"
			case "YYYYMMDD_HHmmss":
				r.dateLayout = "20060102_150405"
			default:
				return r, false
			}
		default:
			return r, false
		}
	}
	// Only three fixed substitutions are allowed. Neither the filename nor the
	// replacement text is interpreted as a second template.
	for _, token := range []string{"{name}", "{seq}", "{date}"} {
		if strings.Count(r.template, token) > 1 {
			return r, false
		}
	}
	literal := strings.NewReplacer("{name}", "", "{seq}", "", "{date}", "").Replace(r.template)
	if literal == r.template || strings.ContainsAny(literal+prefix+suffix, "{}") {
		return r, false
	}
	_, hasReplace := fields["replace"]
	if hasReplace != (r.find != "") || hasReplace && (!strings.Contains(r.template, "{name}") || r.find == r.replace) {
		return r, false
	}
	_, hasStart := fields["start"]
	_, hasWidth := fields["width"]
	if r.width < 1 || r.width > 9 || r.start+count-1 > maxSequence || (hasStart || hasWidth) && !strings.Contains(r.template, "{seq}") {
		return r, false
	}
	if strings.Contains(r.template, "{date}") {
		if r.dateLayout == "" {
			r.dateLayout = "2006-01-02"
		}
	} else if r.dateLayout != "" {
		return r, false
	}
	r.template = prefix + r.template + suffix
	return r, r.template != "{name}" || hasReplace
}

func renameExtension(name string) string {
	for _, suffix := range []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst"} {
		if len(name) > len(suffix) && strings.EqualFold(name[len(name)-len(suffix):], suffix) {
			return name[len(name)-len(suffix):]
		}
	}
	return path.Ext(name)
}

func (r renameRule) apply(item *PlanItem, file model.Obj, index int) bool {
	original := file.GetName()
	ext := renameExtension(original)
	stem := strings.TrimSuffix(original, ext)
	match := &renameMatch{Template: r.template, Find: r.find, Replace: r.replace}
	if r.find != "" {
		match.Replacements = strings.Count(stem, r.find)
		if match.Replacements == 0 {
			item.State = "rename_no_match"
			return false
		}
		stem = strings.ReplaceAll(stem, r.find, r.replace)
	}
	if r.dateLayout != "" {
		modified := file.ModTime().UTC()
		if !knownModification(modified) {
			item.State = "unknown_modified"
			return false
		}
		match.Date = modified.Format(r.dateLayout)
	}
	if strings.Contains(r.template, "{seq}") {
		match.Sequence = fmt.Sprintf("%0*d", r.width, r.start+index)
	}
	name := strings.NewReplacer("{name}", stem, "{date}", match.Date, "{seq}", match.Sequence).Replace(r.template) + ext
	if name == original {
		item.State = "rename_unchanged"
		return false
	}
	// Validate the component before joining it. In particular, an extensionless
	// file must not acquire an executable extension through a literal suffix.
	if len(name) > 255 || utils.ValidateNameComponent(name) != nil || strings.TrimSpace(name) != name ||
		strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.ContainsAny(name, `:*?"<>|`) ||
		path.Ext(name) != path.Ext(original) || utils.MappingName(name) != name {
		item.State = "invalid_generated_name"
		return false
	}
	target := path.Join(path.Dir(item.Source), name)
	if !safePlanPath(target) {
		item.State = "invalid_generated_name"
		return false
	}
	item.Target = target
	item.RenameRule = match
	return true
}
