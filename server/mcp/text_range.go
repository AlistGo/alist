package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/stream"
	"github.com/alist-org/alist/v3/pkg/http_range"
	"github.com/alist-org/alist/v3/pkg/utils"
)

func hasRangeVersion(obj model.Obj) bool {
	return !obj.ModTime().IsZero() || len(obj.GetHash().Export()) > 0
}

// Bind ranged reads to a live object, not a cached link. For ID-based drivers
// walk from the mount root so a moved object cannot outlive its permitted path.
func rangeSource(ctx context.Context, abs, ext string) (location, string) {
	d, actual, err := op.GetStorageAndActualPath(abs)
	if err != nil || d != op.GetSingleStorage(abs) || !contains(policy(ctx), abs, d.GetStorage().ID) {
		return location{}, "NOT_FOUND"
	}
	src := location{storage: d, dir: path.Dir(actual)}
	if d.Config().CheckStatus && d.GetStorage().Status != op.WORK {
		return location{}, "NOT_FOUND"
	}
	if getter, ok := d.(driver.Getter); ok && d.GetStorage().Driver == "Local" {
		src.obj, err = getter.Get(ctx, actual)
		if err != nil {
			return location{}, "NOT_FOUND"
		}
	} else {
		_, files, err := src.liveListing(ctx)
		if err != nil {
			return location{}, "NOT_FOUND"
		}
		for _, obj := range files {
			if obj.GetName() != path.Base(abs) {
				continue
			}
			if src.obj != nil {
				return location{}, "NOT_FOUND"
			}
			src.obj = model.UnwrapObj(obj)
		}
	}
	f := src.obj
	if f == nil || f.GetName() != path.Base(abs) || !textCandidate(f) || utils.Ext(f.GetName()) != ext || f.GetSize() <= maxTextSize {
		return location{}, "FILE_CHANGED"
	}
	if !hasRangeVersion(f) {
		return location{}, "UNKNOWN_VERSION"
	}
	return src, ""
}

func largeTextPage(ctx context.Context, abs, ext, cursor string, maxBytes int) (contentPage, string) {
	src, failure := rangeSource(ctx, abs, ext)
	if failure != "" {
		return contentPage{}, failure
	}
	size := int(src.obj.GetSize())
	// This identifier describes the driver revision, not a digest of all file
	// bytes. Keep its namespace separate from fully validated small files.
	snapshot := src.version(true)
	metadata, _ := json.Marshal([]any{abs, size, snapshot})
	version := fmt.Sprintf("range-%x", sha256.Sum256(metadata))
	start, failure := pageStart(cursor, version, size)
	if failure != "" {
		return contentPage{}, failure
	}
	n := min(maxBytes, size-start)
	link, err := src.storage.Link(ctx, src.obj, model.LinkArgs{Header: http.Header{}})
	if err != nil || link == nil {
		return contentPage{}, "READ_FAILED"
	}
	data, failure := readTextRange(ctx, src.obj, link, start, n)
	if failure != "" {
		return contentPage{}, failure
	}
	if src.storage != op.GetSingleStorage(abs) || src.version(true) != snapshot {
		return contentPage{}, "FILE_CHANGED"
	}
	if start > 0 && !utf8.RuneStart(data[0]) {
		return contentPage{}, "INVALID_CURSOR"
	}
	if start+n < size {
		// The next request re-reads an incomplete final code point in full.
		i := len(data) - 1
		for i > 0 && !utf8.RuneStart(data[i]) {
			i--
		}
		if !utf8.FullRune(data[i:]) {
			data = data[:i]
		}
	}
	if len(data) == 0 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return contentPage{}, "UNSUPPORTED_TEXT"
	}
	return contentPage{data: data, version: version, offset: start, total: size, mode: "metadata"}, ""
}

func readTextRange(ctx context.Context, file model.Obj, link *model.Link, start, n int) ([]byte, string) {
	r := http_range.Range{Start: int64(start), Length: int64(n)}
	var reader io.Reader
	if link.MFile == nil && link.RangeReadCloser == nil {
		// The general download path can emulate ranges by discarding a prefix.
		// Never do this when a client pages repeatedly through a large file.
		if !strings.HasPrefix(link.URL, "https://") && !strings.HasPrefix(link.URL, "http://") {
			return nil, "RANGE_UNAVAILABLE"
		}
		resp, err := stream.RequestRangedHttp(ctx, link, r.Start, r.Length)
		if err != nil {
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			return nil, "READ_FAILED"
		}
		defer resp.Body.Close()
		value := resp.Header.Get("Content-Range")
		first, last, err := http_range.ParseContentRange(value)
		_, total, _ := strings.Cut(value, "/")
		if err != nil || resp.StatusCode != http.StatusPartialContent || first != r.Start || last != r.Start+r.Length-1 || total != strconv.FormatInt(file.GetSize(), 10) {
			return nil, "RANGE_UNAVAILABLE"
		}
		reader = &stream.RateLimitReader{Reader: resp.Body, Limiter: stream.ServerDownloadLimit, Ctx: ctx}
	} else {
		ss, err := stream.NewSeekableStream(stream.FileStream{Ctx: ctx, Obj: file, Closers: utils.EmptyClosers()}, link)
		if err != nil {
			return nil, "READ_FAILED"
		}
		defer ss.Close()
		reader, err = ss.RangeRead(r)
		if err != nil {
			return nil, "RANGE_UNAVAILABLE"
		}
		if closer, ok := reader.(io.Closer); ok {
			defer closer.Close()
		}
	}
	data, err := readExact(reader, n)
	if err != nil {
		return nil, "READ_FAILED"
	}
	if f, ok := link.MFile.(*os.File); ok {
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() != file.GetSize() || !info.ModTime().Equal(file.ModTime()) {
			return nil, "FILE_CHANGED"
		}
	}
	return data, ""
}
