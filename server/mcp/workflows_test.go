package mcp

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func fixtureRequest(t *testing.T, args string) mcp.CallToolRequest {
	t.Helper()
	var r mcp.CallToolRequest
	require.NoError(t, json.Unmarshal([]byte(`{"params":{"name":"test","arguments":`+args+`}}`), &r))
	return r
}

func TestDocumentSelections(t *testing.T) {
	for _, tc := range []struct {
		ext, args string
		ok        bool
	}{
		{"pdf", `{"start":1,"count":20}`, true}, {"pdf", `{"count":21}`, false},
		{"xlsx", `{"start":3}`, false}, {"xlsx", `{"start":1048576,"count":2,"sheet":"统计"}`, false},
		{"xlsx", `{"list_sheets":true,"sheet":"统计"}`, false},
		{"docx", `{"start":0}`, false}, {"docx", `{"count":1.5}`, false},
	} {
		_, ok := parseSelection(fixtureRequest(t, tc.args), tc.ext)
		require.Equal(t, tc.ok, ok, tc.args)
	}
	doc := officeFixture(t, map[string]string{"word/document.xml": `<document><p><t>omit</t></p><p><t>第二段</t></p></document>`})
	b, err := extractSelectedDocument(t.Context(), "docx", doc, documentSelection{Start: 2, Count: 1, Unit: "paragraph"})
	require.NoError(t, err)
	require.Contains(t, string(b), "第二段")
	require.NotContains(t, string(b), "omit")
	book := officeFixture(t, map[string]string{
		"xl/workbook.xml":            `<workbook><sheets><sheet name="统计" r:id="a"/><sheet name="hidden" state="hidden" r:id="b"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="a" Target="worksheets/a.xml"/><Relationship Id="b" Target="worksheets/b.xml"/></Relationships>`,
		"xl/worksheets/a.xml":        `<worksheet><row r="1"><c><v>skip</v></c></row><row r="12"><c r="B12"><v>123</v></c></row></worksheet>`,
		"xl/worksheets/b.xml":        `<worksheet><row><c><v>secret</v></c></row></worksheet>`,
	})
	b, err = extractSelectedDocument(t.Context(), "xlsx", book, documentSelection{Sheet: "统计", Start: 12, Count: 1, Unit: "row"})
	require.NoError(t, err)
	require.Contains(t, string(b), "123")
	require.NotContains(t, string(b), "skip")
	_, err = extractSelectedDocument(t.Context(), "xlsx", book, documentSelection{Sheet: "hidden"})
	require.Error(t, err)
}

func TestOrganizationBoundaries(t *testing.T) {
	modified := time.Date(2026, 1, 1, 1, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
	file := &model.Object{Name: "周报.tar.gz", Modified: modified}
	item := PlanItem{Source: "/in/周报.tar.gz"}
	r, ok := parseRenameRule(map[string]any{"template": "{date}_{seq}_{name}", "start": float64(99), "width": float64(2)}, 2)
	require.True(t, ok)
	require.True(t, r.apply(&item, file, 1))
	require.Equal(t, "/in/2025-12-31_100_周报.tar.gz", item.Target)
	rule, ok := parseOrganizeRule(map[string]any{"dst_dir": "/out", "extension": "GZ", "min_bytes": float64(0), "max_bytes": float64(0), "modified_before": "2026-01-01", "modified_from": "2025-12-31"})
	require.True(t, ok)
	require.True(t, item.applyRules(file, []organizeRule{rule}))
	require.True(t, monthlyRule(nil)(&item, file, 0))
	require.Equal(t, "/out/2025/12/周报.tar.gz", item.Target)
	require.False(t, item.applyRules(file, []organizeRule{rule, rule}))
	require.Equal(t, "ambiguous_rule", item.State)
	file.Modified = time.Time{}
	require.False(t, item.applyRules(file, []organizeRule{rule}))
	require.Equal(t, "unknown_modified", item.State)
	targets, reason := directoryTargets(fixtureRequest(t, `{"base_dir":"/out","months":["2025-12","2026-01","2026-02"]}`))
	require.Empty(t, reason)
	require.Equal(t, []string{"/out/2025", "/out/2025/12", "/out/2026", "/out/2026/01", "/out/2026/02"}, targets)
	for _, bad := range []string{`{"base_dir":"/out","months":["2026-13"]}`, `{"base_dir":"/out","paths":["../x"]}`, `{"base_dir":"/out","paths":["A/x","a/y"]}`} {
		_, reason = directoryTargets(fixtureRequest(t, bad))
		require.NotEmpty(t, reason)
	}
	plan := Plan{State: "interrupted", Operation: "move", Items: []PlanItem{{State: "succeeded"}, {State: "interrupted"}}}
	require.Equal(t, 1, plan.uncertainItem())
	plan.Items[0].State = "interrupted"
	require.Equal(t, -1, plan.uncertainItem())
	plan.Operation = "copy"
	plan.Items[0].State = "succeeded"
	require.Equal(t, -1, plan.uncertainItem())
}
