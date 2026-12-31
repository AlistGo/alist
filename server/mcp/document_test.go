package mcp

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func officeFixture(t *testing.T, parts map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, content := range parts {
		w, err := z.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	return buf.Bytes()
}

func TestOfficeDocument(t *testing.T) {
	ctx := context.Background()
	doc := func(s string) []byte { return officeFixture(t, map[string]string{"word/document.xml": s}) }
	text, err := extractDocument(ctx, "docx", doc(`<w:document xmlns:w="word"><w:p><w:t>周报 &amp; </w:t><w:tab/><w:t>二</w:t><w:br/><w:delText>deleted</w:delText></w:p></w:document>`))
	require.NoError(t, err)
	require.Equal(t, "周报 & \t二\n\n", string(text))
	for _, s := range []string{"<document>", "<bad/>", "<!DOCTYPE x><document/>", "<document><t>" + strings.Repeat("x", maxTextSize+1) + "</t></document>"} {
		_, err = extractDocument(ctx, "docx", doc(s))
		require.Error(t, err)
	}
	_, err = extractDocument(ctx, "docx", make([]byte, maxDocumentSize+1))
	require.Error(t, err)
	c, cancel := context.WithCancel(ctx)
	cancel()
	_, err = extractDocument(c, "docx", doc("<document/>"))
	require.Error(t, err)
	parts := map[string]string{
		"xl/workbook.xml":            `<workbook><sheets><sheet name="统计" r:id="a"/><sheet name="hidden" state="hidden" r:id="b"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships><Relationship Id="a" Target="/xl/worksheets/sheet2.xml"/><Relationship Id="b" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   "<worksheet>invalid",
		"xl/sharedStrings.xml":       "<sst><si><r><t>机</t></r><r><t>票</t></r></si></sst>",
		"xl/worksheets/sheet2.xml":   `<worksheet><row><c r="A1" t="s"><v>0</v></c><c r="B1"><f>1+1</f><v>2</v></c></row><row><c r="A2" t="inlineStr"><is><t>合计</t></is></c></row><row hidden="1"><c><v>hidden</v></c></row></worksheet>`,
	}
	text, err = extractDocument(ctx, "xlsx", officeFixture(t, parts))
	require.NoError(t, err)
	require.Equal(t, "[统计]\nA1=机票\tB1=2\nA2=合计\n", string(text))
	parts["xl/worksheets/sheet2.xml"] = "<worksheet><row>" + strings.Repeat(`<c t="s"><v>0</v></c>`, 3) + "</row></worksheet>"
	parts["xl/sharedStrings.xml"] = "<sst><si><t>" + strings.Repeat("s", 1<<20) + "</t></si></sst>"
	_, err = extractDocument(ctx, "xlsx", officeFixture(t, parts))
	require.Error(t, err)
}

func TestPDFDocument(t *testing.T) {
	exe := pdfConverter()
	t.Setenv("ALIST_MCP_PDFTOTEXT", "pdftotext")
	require.Empty(t, pdfConverter())
	_, err := extractDocument(t.Context(), "pdf", []byte("%PDF-"))
	require.Error(t, err)
	if exe == "" {
		t.Skip("set ALIST_MCP_PDFTOTEXT to exercise the operator-installed converter")
	}
	t.Setenv("ALIST_MCP_PDFTOTEXT", exe)
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	content := "BT /F 16 Tf 30 150 Td (Hello AList) Tj ET\n"
	objects := []string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Count 1 /Kids [3 0 R] >>", "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 300] /Resources << /Font << /F 4 0 R >> >> /Contents 5 0 R >>", "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>", fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(content), content)}
	var xref strings.Builder
	xref.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for i, obj := range objects {
		fmt.Fprintf(&xref, "%010d 00000 n \n", buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	fmt.Fprintf(&buf, "%strailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref.String(), buf.Len())
	text, err := extractDocument(t.Context(), "pdf", buf.Bytes())
	require.NoError(t, err)
	require.Contains(t, string(text), "Hello AList")
}
