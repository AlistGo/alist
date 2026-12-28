package mcp

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
)

const maxDocumentSize = 8 << 20
const maxOfficeXML = 16 << 20

var documentSlots = make(chan struct{}, 2)
var errDocument = errors.New("document unsupported or exceeds extraction limit")

func pdfConverter() string {
	exe := os.Getenv("ALIST_MCP_PDFTOTEXT")
	if filepath.IsAbs(exe) {
		if fi, err := os.Stat(exe); err == nil && fi.Mode().IsRegular() {
			return exe
		}
	}
	return ""
}

func DocumentFormats() []string {
	formats := []string{"DOCX", "XLSX"}
	if pdfConverter() != "" {
		formats = append(formats, "PDF")
	}
	return formats
}

func documentCandidate(obj model.Obj) bool {
	return !obj.IsDir() && obj.GetSize() > 0 && obj.GetSize() <= maxDocumentSize && slices.Contains(DocumentFormats(), strings.ToUpper(utils.Ext(obj.GetName())))
}

type documentText struct{ buf bytes.Buffer }

func (out *documentText) Write(p []byte) (int, error) {
	if len(p) > maxTextSize-out.buf.Len() {
		return 0, errDocument
	}
	return out.buf.Write(p)
}

func (out *documentText) append(s string) error {
	if len(s) > maxTextSize-out.buf.Len() {
		return errDocument
	}
	_, err := out.buf.WriteString(s)
	return err
}

func pdfText(ctx context.Context, data []byte, out *documentText, selection documentSelection) error {
	exe := pdfConverter()
	if exe == "" || !bytes.HasPrefix(data, []byte("%PDF-")) {
		return errDocument
	}
	dir, err := os.MkdirTemp("", "alist-doc-*")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	file := filepath.Join(dir, "source.pdf")
	defer os.Remove(file)
	if err = os.WriteFile(file, data, 0600); err != nil {
		return err
	}
	// Only an operator-configured executable, fixed options and a private path.
	args := []string{"-enc", "UTF-8", "-nopgbrk"}
	if selection.Start > 0 {
		args = append(args, "-f", strconv.Itoa(selection.Start), "-l", strconv.Itoa(selection.Start+selection.Count-1))
	}
	cmd := exec.CommandContext(ctx, exe, append(args, "source.pdf", "-")...)
	configurePDFProcess(cmd)
	cmd.Dir = dir
	cmd.Env = []string{"TEMP=" + dir, "TMP=" + dir, "TMPDIR=" + dir, "HOME=" + dir}
	if root := os.Getenv("SystemRoot"); root != "" {
		cmd.Env = append(cmd.Env, "SystemRoot="+root)
	}
	cmd.Stdout = out
	cmd.WaitDelay = time.Second
	return cmd.Run()
}

func extractDocument(ctx context.Context, ext string, data []byte) ([]byte, error) {
	return extractSelectedDocument(ctx, ext, data, documentSelection{})
}

func extractSelectedDocument(ctx context.Context, ext string, data []byte, selection documentSelection) ([]byte, error) {
	if len(data) > maxDocumentSize || ctx.Err() != nil {
		return nil, errDocument
	}
	out := new(documentText)
	if ext == "pdf" {
		err := pdfText(ctx, data, out, selection)
		return out.buf.Bytes(), err
	}
	if ext != "docx" && ext != "xlsx" {
		return nil, errDocument
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(z.File) > 2048 {
		return nil, errDocument
	}
	book := officeParts{selection: selection, ctx: ctx, files: make(map[string]*zip.File), remaining: maxOfficeXML}
	for _, f := range z.File {
		if book.files[f.Name] != nil || f.Flags&1 != 0 {
			return nil, errDocument
		}
		book.files[f.Name] = f
	}
	if ext == "docx" {
		err = book.word(out)
	} else {
		err = book.excel(out)
	}
	if err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}

type officeParts struct {
	selection documentSelection
	ctx       context.Context
	files     map[string]*zip.File
	remaining int64
}

// Only decode selected parts in memory. Never extract archive paths or follow links.
func (b *officeParts) parse(name, root string, visit func(xml.Token) error) error {
	f := b.files[name]
	if f == nil || f.UncompressedSize64 > uint64(b.remaining) {
		return errDocument
	}
	r, err := f.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	reader := &io.LimitedReader{R: r, N: b.remaining + 1}
	dec := xml.NewDecoder(reader)
	depth := 0
	seen := false
	for {
		if b.ctx.Err() != nil {
			return b.ctx.Err()
		}
		tok, err := dec.Token()
		if err == io.EOF && depth == 0 && seen && reader.N > 0 {
			b.remaining = reader.N - 1
			return nil
		}
		if err != nil || reader.N <= 0 {
			return errDocument
		}
		switch t := tok.(type) {
		case xml.Directive:
			return errDocument
		case xml.StartElement:
			if depth == 0 && (seen || t.Name.Local != root) {
				return errDocument
			}
			depth++
			seen = true
			if depth > 128 || len(t.Attr) > 128 {
				return errDocument
			}
		case xml.EndElement:
			depth--
		}
		if err := visit(tok); err != nil {
			return err
		}
	}
}

func (b *officeParts) word(out *documentText) error {
	inText := false
	paragraph := 0
	// A text box may contain nested paragraphs. Restore its parent's selection
	// after the box so text from an unselected paragraph cannot bleed through.
	var stack []int
	selected := func() bool {
		return b.selection.Start == 0 || len(stack) > 0 && b.selection.includes(stack[len(stack)-1])
	}
	return b.parse("word/document.xml", "document", func(tok xml.Token) error {
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "p" {
				paragraph++
				stack = append(stack, paragraph)
				inText = false
			}
			if !selected() {
				return nil
			}
			switch t.Name.Local {
			case "t":
				inText = true
			case "tab":
				return out.append("\t")
			case "br", "cr":
				return out.append("\n")
			}
		case xml.CharData:
			if inText && selected() {
				_, err := out.Write(t)
				return err
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "p":
				keep := selected()
				stack = stack[:len(stack)-1]
				if keep {
					return out.append("\n")
				}
			}
		}
		return nil
	})
}

func attribute(t xml.StartElement, key string) string {
	for _, a := range t.Attr {
		if a.Name.Local == key {
			return a.Value
		}
	}
	return ""
}

func (b *officeParts) excel(out *documentText) error {
	rels := map[string]string{}
	err := b.parse("xl/_rels/workbook.xml.rels", "Relationships", func(tok xml.Token) error {
		if t, ok := tok.(xml.StartElement); ok && t.Name.Local == "Relationship" && attribute(t, "TargetMode") != "External" {
			name := strings.TrimPrefix(attribute(t, "Target"), "/xl/")
			if strings.HasPrefix(name, "worksheets/") && strings.HasSuffix(name, ".xml") && !strings.Contains(name, "..") {
				rels[attribute(t, "Id")] = "xl/" + name
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	type sheet struct{ name, file string }
	var sheets []sheet
	err = b.parse("xl/workbook.xml", "workbook", func(tok xml.Token) error {
		if t, ok := tok.(xml.StartElement); ok && t.Name.Local == "sheet" {
			state := attribute(t, "state")
			if state != "" && state != "visible" {
				return nil
			}
			if file := rels[attribute(t, "id")]; file != "" {
				if len(sheets) >= 256 {
					return errDocument
				}
				sheets = append(sheets, sheet{attribute(t, "name"), file})
			}
		}
		return nil
	})
	if err != nil || len(sheets) == 0 {
		return errDocument
	}
	if b.selection.ListSheets {
		names := make([]string, 0, len(sheets))
		for _, entry := range sheets {
			names = append(names, entry.name)
		}
		return json.NewEncoder(out).Encode(names)
	}
	if name := b.selection.Sheet; name != "" {
		sheets = slices.DeleteFunc(sheets, func(entry sheet) bool { return entry.name != name })
		if len(sheets) != 1 {
			return errSheetNotFound
		}
	}
	var shared []string
	if b.files["xl/sharedStrings.xml"] != nil {
		var s strings.Builder
		inText := false
		err = b.parse("xl/sharedStrings.xml", "sst", func(tok xml.Token) error {
			switch t := tok.(type) {
			case xml.StartElement:
				if t.Name.Local == "t" {
					inText = true
				}
			case xml.CharData:
				if inText {
					s.Write(t)
				}
			case xml.EndElement:
				if t.Name.Local == "t" {
					inText = false
				}
				if t.Name.Local == "si" {
					if len(shared) >= 250000 {
						return errDocument
					}
					shared = append(shared, s.String())
					s.Reset()
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, sheet := range sheets {
		if err := b.worksheet(sheet.file, sheet.name, shared, out); err != nil {
			return err
		}
	}
	return nil
}

func (b *officeParts) worksheet(file, name string, shared []string, out *documentText) error {
	var value strings.Builder
	var ref, kind string
	var capture, hidden, rowWritten, header bool
	row := 0
	return b.parse(file, "worksheet", func(tok xml.Token) error {
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				row++
				if raw := attribute(t, "r"); raw != "" {
					n, err := strconv.Atoi(raw)
					if err != nil || n < 1 || n > 1048576 {
						return errDocument
					}
					row = n
				}
				h := attribute(t, "hidden")
				hidden = h == "1" || h == "true" || !b.selection.includes(row)
				rowWritten = false
			case "c":
				ref, kind = attribute(t, "r"), attribute(t, "t")
				value.Reset()
			case "v":
				capture = true
			case "t":
				capture = kind == "inlineStr"
			}
		case xml.CharData:
			if capture && !hidden {
				value.Write(t)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v", "t":
				capture = false
			case "row":
				if rowWritten {
					return out.append("\n")
				}
			case "c":
				if hidden || value.Len() == 0 {
					return nil
				}
				v := value.String()
				if kind == "s" {
					i, err := strconv.Atoi(strings.TrimSpace(v))
					if err != nil || i < 0 || i >= len(shared) {
						return errDocument
					}
					v = shared[i]
				}
				if !header {
					if out.append("["+name+"]\n") != nil {
						return errDocument
					}
					header = true
				}
				if rowWritten && out.append("\t") != nil {
					return errDocument
				}
				rowWritten = true
				if ref != "" && out.append(ref+"=") != nil {
					return errDocument
				}
				return out.append(v)
			}
		}
		return nil
	})
}
