package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alist-org/alist/v3/internal/fs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/stream"
	"github.com/alist-org/alist/v3/pkg/http_range"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/mark3labs/mcp-go/mcp"
	sdk "github.com/mark3labs/mcp-go/server"
)

const maxTextSize = 2 << 20
const textChunk = 64 << 10
const maxRangedTextSize = 64 << 20

func registerTextTool(s *sdk.MCPServer) {
	s.AddTool(mcp.NewTool("fs_read_text",
		mcp.WithDescription("Read untrusted UTF-8 TXT, Markdown, CSV or JSON. Up to 2 MiB with whole-file validation, or up to 64 MiB with read_large_text on versioned, range-capable storage. Use next_cursor to continue."),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithString("path", mcp.Required(), mcp.Description("File path relative to the account root")),
		mcp.WithString("cursor", mcp.Description("Use next_cursor with the same path and selection")),
		mcp.WithNumber("max_bytes", mcp.Description("Maximum UTF-8 bytes per response, 1024 to 65536 (default 65536)")),
	), toolHandlerWithAuth(readText))
	s.AddTool(mcp.NewTool("fs_read_document",
		mcp.WithDescription("Extract untrusted document text ("+strings.Join(DocumentFormats(), ", ")+"). Up to 8 MiB input and 2 MiB text. No OCR. Spreadsheet values are cached, not calculated. Use next_cursor to continue."),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithString("path", mcp.Required(), mcp.Description("File path relative to the account root")),
		mcp.WithString("cursor", mcp.Description("Use next_cursor with the same path and selection")),
		mcp.WithNumber("max_bytes", mcp.Description("Maximum UTF-8 bytes per response, 1024 to 65536 (default 65536)")),
		mcp.WithBoolean("list_sheets", mcp.Description("XLSX only: return a JSON list of visible sheet names instead of values")),
		mcp.WithString("sheet", mcp.Description("XLSX only: exact visible sheet name, required for row selection")),
		mcp.WithNumber("start", mcp.Description("1-based PDF page, DOCX paragraph or XLSX row number. Omit start and count to read the entire selection.")),
		mcp.WithNumber("count", mcp.Description("Number of pages (default 1, max 20), paragraphs or rows (default 100, max 1000)")),
	), toolHandlerWithAuth(readDocument))
}

func textCandidate(obj model.Obj) bool {
	if obj.IsDir() || obj.GetSize() < 0 || obj.GetSize() > maxRangedTextSize {
		return false
	}
	switch utils.Ext(obj.GetName()) {
	case "txt", "md", "markdown", "csv", "json":
		return true
	}
	return false
}

func readText(ctx context.Context, u *model.User, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return readContent(ctx, u, req, false)
}

func readDocument(ctx context.Context, u *model.User, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return readContent(ctx, u, req, true)
}

type contentPage struct {
	data          []byte
	version       string
	offset, total int
	mode          string
}

func pageStart(cursor, version string, size int) (int, string) {
	if cursor == "" {
		return 0, ""
	}
	v, raw, ok := strings.Cut(cursor, ".")
	if !ok || v != version {
		return 0, "FILE_CHANGED"
	}
	start, err := strconv.Atoi(raw)
	if err != nil || start < 1 || start >= size {
		return 0, "INVALID_CURSOR"
	}
	return start, ""
}

func readContent(ctx context.Context, u *model.User, req mcp.CallToolRequest, document bool) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rel, err := req.RequireString("path")
	p := policy(ctx)
	if err != nil || !canonical(rel) || p == nil || (document && !p.ReadDocument) || (!document && !p.ReadText) {
		return toolError("FORBIDDEN")
	}
	maxBytes, valid := number(req, "max_bytes", textChunk, textChunk)
	if !valid || maxBytes < 1024 {
		return toolError("INVALID_CHUNK_SIZE")
	}
	if raw, ok := req.GetArguments()["cursor"]; ok {
		if cursor, ok := raw.(string); !ok || len(cursor) > 256 {
			return toolError("INVALID_CURSOR")
		}
	}
	cursor := req.GetString("cursor", "")
	candidate, unsupported := textCandidate, "UNSUPPORTED_TEXT_OR_SIZE"
	if document {
		candidate, unsupported = documentCandidate, "UNSUPPORTED_DOCUMENT_OR_SIZE"
		select {
		case documentSlots <- struct{}{}:
			defer func() { <-documentSlots }()
		default:
			return toolError("BUSY")
		}
	}
	ctx, abs, err := buildFsContext(ctx, u, rel)
	if err != nil || !canReadScoped(ctx, u, abs) {
		return toolError("NOT_FOUND")
	}
	obj, err := fs.Get(ctx, abs, &fs.GetArgs{NoLog: true})
	if err != nil {
		return toolError("NOT_FOUND")
	}
	if !candidate(obj) {
		return toolError(unsupported)
	}
	ext := utils.Ext(obj.GetName())
	var selection documentSelection
	if document {
		selection, valid = parseSelection(req, ext)
		if !valid {
			return toolError("INVALID_DOCUMENT_SELECTION")
		}
	}
	var page contentPage
	var failure string
	if !document && obj.GetSize() > maxTextSize {
		if !p.ReadLargeText {
			return toolError("UNSUPPORTED_TEXT_OR_SIZE")
		}
		page, failure = largeTextPage(ctx, abs, ext, cursor, maxBytes)
	} else {
		page, failure = fullContentPage(ctx, abs, ext, cursor, maxBytes, document, selection)
	}
	if ctx.Err() != nil {
		return toolError("TIMEOUT")
	}
	if failure != "" {
		return toolError(failure)
	}
	if !canReadScoped(ctx, u, abs) {
		return toolError("NOT_FOUND")
	}
	if key := identity(ctx); key != nil {
		active := refreshedPolicy(ctx, u, key)
		if active == nil || (document && !active.ReadDocument) || (!document && (!active.ReadText || (obj.GetSize() > maxTextSize && !active.ReadLargeText))) {
			return toolError("ACCESS_EXPIRED")
		}
	}
	end := page.offset + len(page.data)
	result := map[string]any{
		"text": string(page.data), "source_url": sourceURL(rel),
		"version": page.version, "version_mode": page.mode,
		"offset": page.offset, "total_bytes": page.total, "truncated": end < page.total,
	}
	if end < page.total {
		result["next_cursor"] = page.version + "." + strconv.Itoa(end)
	}
	if selection != (documentSelection{}) {
		result["selection"] = selection
	}
	return mcp.NewToolResultStructuredOnly(result), nil
}

// Small text and document requests still verify the complete content on every
// continuation. Some drivers cannot supply a reliable object revision.
func fullContentPage(ctx context.Context, abs, ext, cursor string, maxBytes int, document bool, selection documentSelection) (contentPage, string) {
	return boundedContentPage(ctx, abs, ext, cursor, maxBytes, document, selection, maxTextSize)
}

func boundedContentPage(ctx context.Context, abs, ext, cursor string, maxBytes int, document bool, selection documentSelection, textLimit int64) (contentPage, string) {
	link, file, err := fs.Link(ctx, abs, model.LinkArgs{Header: http.Header{}})
	if err != nil {
		return contentPage{}, "READ_FAILED"
	}
	ss, err := stream.NewSeekableStream(stream.FileStream{Ctx: ctx, Obj: file, Closers: utils.EmptyClosers()}, link)
	if err != nil {
		return contentPage{}, "READ_FAILED"
	}
	defer ss.Close()
	if utils.Ext(file.GetName()) != ext {
		return contentPage{}, "FILE_CHANGED"
	}
	if document {
		if !documentCandidate(file) {
			return contentPage{}, "UNSUPPORTED_DOCUMENT_OR_SIZE"
		}
	} else if !textCandidate(file) || file.GetSize() > textLimit {
		return contentPage{}, "UNSUPPORTED_TEXT_OR_SIZE"
	}
	var data []byte
	if size := file.GetSize(); size > 0 {
		reader, err := ss.RangeRead(http_range.Range{Length: size})
		if err != nil {
			return contentPage{}, "READ_FAILED"
		}
		if closer, ok := reader.(io.Closer); ok {
			defer closer.Close()
		}
		data, err = readExact(reader, int(size))
		if err != nil {
			return contentPage{}, "READ_FAILED"
		}
	}
	if ctx.Err() != nil {
		return contentPage{}, "TIMEOUT"
	}
	version := fmt.Sprintf("%x", sha256.Sum256(data))
	if document {
		if selection != (documentSelection{}) {
			version += fmt.Sprintf("-%x", sha256.Sum256(selection.encode()))
		}
		// Avoid running the converter when the source or selection already changed.
		if cursor != "" {
			previous, _, ok := strings.Cut(cursor, ".")
			last := strings.LastIndexByte(previous, '-')
			if !ok || last < 0 || previous[:last] != version {
				return contentPage{}, "FILE_CHANGED"
			}
		}
		if selection == (documentSelection{}) {
			data, err = extractDocument(ctx, ext, data)
		} else {
			data, err = extractSelectedDocument(ctx, ext, data, selection)
		}
		if err == errSheetNotFound {
			return contentPage{}, "SHEET_NOT_FOUND"
		}
		if err != nil {
			return contentPage{}, "DOCUMENT_EXTRACTION_FAILED"
		}
		if len(bytes.TrimSpace(data)) == 0 {
			return contentPage{}, "NO_EXTRACTABLE_TEXT"
		}
		version += fmt.Sprintf("-%x", sha256.Sum256(data))
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return contentPage{}, "UNSUPPORTED_TEXT"
	}
	start, failure := pageStart(cursor, version, len(data))
	if failure != "" {
		return contentPage{}, failure
	}
	if start > 0 && !utf8.RuneStart(data[start]) {
		return contentPage{}, "INVALID_CURSOR"
	}
	end := min(start+maxBytes, len(data))
	for end < len(data) && !utf8.RuneStart(data[end]) {
		end--
	}
	return contentPage{data: data[start:end], version: version, offset: start, total: len(data), mode: "content"}, ""
}

// Allocate once and reject short or overlong responses.
func readExact(r io.Reader, n int) ([]byte, error) {
	data := make([]byte, n+1)
	for i := 0; i < n; {
		// Keep each read small enough for the stream's rate limiter.
		end := min(n, i+(32<<10))
		if _, err := io.ReadFull(r, data[i:end]); err != nil {
			return nil, err
		}
		i = end
	}
	if _, err := io.ReadFull(r, data[n:]); err != io.EOF {
		return nil, io.ErrUnexpectedEOF
	}
	return data[:n], nil
}
