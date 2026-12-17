package wps

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/stream"
)

type uploadTicket struct {
	Method  string `json:"method"`
	URL     string `json:"url"`
	Store   string `json:"store"`
	Request struct {
		Headers  map[string]string `json:"headers"`
		FormData map[string]string `json:"formData"`
	} `json:"request"`
	Response struct {
		ExpectCode []int  `json:"expect_code"`
		ArgsETag   string `json:"args_etag"`
		ArgsKey    string `json:"args_key"`
	} `json:"response"`
}

type byteCounter struct {
	ctx context.Context
	n   int64
}

func (c *byteCounter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	c.n += int64(len(p))
	return len(p), nil
}

func (w *Wps) Put(ctx context.Context, dst model.Obj, file model.FileStreamer, up driver.UpdateProgress) error {
	d, ctx, done := w.begin(ctx)
	if d == nil {
		return errNotInitialized
	}
	defer done()
	parent, err := destination(dst)
	if err != nil || file == nil {
		return errs.NotSupport
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	name := file.GetName()
	if strings.HasPrefix(name, ".") {
		// WPS disallows dotfiles. Use one name throughout all three steps.
		name = "_" + name
	}

	// The source stream owns the cached file and cleans it up on Close.
	count := &byteCounter{ctx: ctx}
	h1, h256, md := sha1.New(), sha256.New(), md5.New()
	cached, err := stream.CacheFullInTempFileAndWriter(file, io.MultiWriter(count, h1, h256, md))
	if err != nil {
		return err
	}
	size := count.n
	sha := hex.EncodeToString(h1.Sum(nil))
	var ticket uploadTicket
	// The upload negotiation requires string IDs and size, unlike the commit.
	err = d.request(ctx, http.MethodPut, d.driveURL("/api/v5/files/upload/create_update"), map[string]string{
		"group_id":  strconv.FormatInt(parent.GroupID, 10),
		"parent_id": strconv.FormatInt(parent.FileID, 10),
		"name":      name,
		"sha1":      sha,
		"sha256":    hex.EncodeToString(h256.Sum(nil)),
		"size":      strconv.FormatInt(size, 10),
	}, &ticket)
	if err != nil {
		return err
	}
	var reader io.Reader = driver.NewLimitedUploadFile(ctx, cached)
	if up != nil && size > 0 {
		reader = io.TeeReader(reader, driver.NewProgress(size, model.UpdateProgressWithRange(up, 0, 99)))
	}
	header, data, err := d.upload(ctx, &ticket, reader, name, size)
	if err != nil {
		return err
	}
	etag, key, sha := ticket.receipt(header, data, sha, hex.EncodeToString(md.Sum(nil)))
	err = d.request(ctx, http.MethodPost, d.driveURL("/api/v5/files/file"), map[string]any{
		"etag": etag, "key": key, "storekey": key, "store": cmp.Or(ticket.Store, "ks3"),
		"groupid": parent.GroupID, "parentid": parent.FileID,
		"sha1": sha, "size": size, "name": name,
	}, nil)
	if err == nil && up != nil {
		up(100)
	}
	return err
}

// Buffer only the multipart envelope. Streaming the file between its two
// halves gives the object store an exact Content-Length, even for empty files.
func multipartBody(fields map[string]string, name string, file io.Reader, size int64) (io.Reader, string, int64, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for key, value := range fields {
		if err := mw.WriteField(key, value); err != nil {
			return nil, "", 0, err
		}
	}
	if _, err := mw.CreateFormFile("file", name); err != nil {
		return nil, "", 0, err
	}
	split := buf.Len()
	if err := mw.Close(); err != nil {
		return nil, "", 0, err
	}
	body := io.MultiReader(bytes.NewReader(buf.Bytes()[:split]), file, bytes.NewReader(buf.Bytes()[split:]))
	return body, mw.FormDataContentType(), int64(buf.Len()) + size, nil
}

func (d *driveSession) upload(ctx context.Context, ticket *uploadTicket, body io.Reader, name string, size int64) (http.Header, []byte, error) {
	if err := d.lifetime.Err(); err != nil {
		return nil, nil, err
	}
	method := http.MethodPut
	contentType := ""
	if strings.EqualFold(ticket.Method, http.MethodPost) && len(ticket.Request.FormData) > 0 {
		method = http.MethodPost
		var err error
		body, contentType, size, err = multipartBody(ticket.Request.FormData, name, body, size)
		if err != nil {
			return nil, nil, err
		}
	} else if size == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, method, ticket.URL, body)
	if err != nil || req.URL.Scheme != "https" || req.URL.Host == "" {
		return nil, nil, errors.New("WPS: invalid upload URL")
	}
	req.ContentLength = size
	for key, value := range ticket.Request.Headers {
		if !strings.EqualFold(key, "Cookie") {
			req.Header.Set(key, value)
		}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	// Signed upload URLs must never receive the account Cookie, including
	// through a jar. Keep context cancellation but remove the API timeout.
	client := *d.client
	client.Timeout = 0
	client.Jar = nil
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		// net/url.Error would include the full signed URL.
		return nil, nil, errors.New("WPS: upload request failed")
	}
	defer resp.Body.Close()
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	if len(ticket.Response.ExpectCode) > 0 {
		ok = slices.Contains(ticket.Response.ExpectCode, resp.StatusCode)
	}
	if !ok {
		return nil, nil, fmt.Errorf("WPS upload HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.Header, data, err
}

func (t *uploadTicket) receipt(header http.Header, data []byte, localSHA, localMD5 string) (etag, key, sha string) {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(data, &fields)
	field := func(name string) string {
		var value string
		_ = json.Unmarshal(fields[name], &value)
		return strings.TrimSpace(value)
	}
	arg := func(spec string) string {
		source, name, _ := strings.Cut(strings.TrimSpace(spec), ".")
		switch strings.ToLower(source) {
		case "header":
			return strings.TrimSpace(header.Get(name))
		case "body":
			return field(name)
		default:
			return ""
		}
	}

	// Depending on the object store, the upload result is in headers,
	// JSON or XML. A bare ETag element is also a valid XML response.
	var xmlResult struct {
		XMLName xml.Name
		ETag    string `xml:"ETag"`
		Text    string `xml:",chardata"`
	}
	if len(fields) == 0 && xml.Unmarshal(data, &xmlResult) == nil && xmlResult.XMLName.Local == "ETag" {
		xmlResult.ETag = xmlResult.Text
	}
	xmlETag := strings.Trim(strings.TrimSpace(xmlResult.ETag), `"'`)
	etag = cmp.Or(arg(t.Response.ArgsETag), header.Get("ETag"), field("md5"), xmlETag, localMD5)
	etag = strings.Trim(strings.TrimPrefix(etag, "W/"), `"`)
	key = cmp.Or(arg(t.Response.ArgsKey), header.Get("x-obj-save-key"), header.Get("x-obs-save-key"))
	sha = cmp.Or(field("newfilename"), field("sha1"), xmlETag)
	if sha == "" && len(key) == 40 {
		sha = key
	}
	sha = cmp.Or(sha, localSHA)
	if t.Response.ArgsKey == "" {
		key = ""
	} else if key == "" {
		key = sha
	}
	return etag, key, sha
}
