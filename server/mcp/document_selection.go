package mcp

import (
	"encoding/json"
	"errors"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
)

var errSheetNotFound = errors.New("worksheet unavailable")

// An empty selection retains whole-document behavior for existing clients.
type documentSelection struct {
	Unit       string `json:"unit,omitempty"`
	Start      int    `json:"start,omitempty"`
	Count      int    `json:"count,omitempty"`
	Sheet      string `json:"sheet,omitempty"`
	ListSheets bool   `json:"list_sheets,omitempty"`
}

func documentUnit(ext string) string {
	switch ext {
	case "pdf":
		return "page"
	case "docx":
		return "paragraph"
	case "xlsx":
		return "row"
	}
	return ""
}

func parseSelection(req mcp.CallToolRequest, ext string) (documentSelection, bool) {
	var s documentSelection
	args := req.GetArguments()
	if v, ok := args["list_sheets"]; ok {
		flag, valid := v.(bool)
		if !valid || ext != "xlsx" {
			return s, false
		}
		s.ListSheets = flag
	}
	if v, ok := args["sheet"]; ok {
		name, valid := v.(string)
		if !valid || ext != "xlsx" || s.ListSheets || name == "" || len(name) > 256 || !utf8.ValidString(name) {
			return s, false
		}
		s.Sheet = name
	}
	_, start := args["start"]
	_, count := args["count"]
	if !start && !count {
		return s, true
	}
	if s.ListSheets || ext == "xlsx" && s.Sheet == "" {
		return s, false
	}
	s.Unit = documentUnit(ext)
	if s.Unit == "" {
		return s, false
	}
	maxCount, defaultCount := 1000, 100
	if ext == "pdf" {
		maxCount, defaultCount = 20, 1
	}
	var ok bool
	s.Start, ok = number(req, "start", 1, 1048576)
	if !ok || s.Start == 0 {
		return s, false
	}
	s.Count, ok = number(req, "count", defaultCount, maxCount)
	return s, ok && s.Count > 0 && s.Start+s.Count-1 <= 1048576
}

func (s documentSelection) includes(n int) bool {
	return s.Start == 0 || n >= s.Start && n < s.Start+s.Count
}

func (s documentSelection) encode() []byte {
	data, _ := json.Marshal(s)
	return data
}
