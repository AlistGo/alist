package vivo_cloud

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
)

// Upload answers of the file host.
const (
	uploadDone    = 26004 // the data is already there
	uploadConfirm = 25999 // stored, but the checksum must be confirmed
)

// checksums are the MD5 of the whole file and of each part, as the web app
// computes them ("checkSumVersion 2").
type checksums struct {
	file  string
	parts []string
}

func md5Parts(r io.ReaderAt, size, partSize int64) (checksums, error) {
	whole := md5.New()
	var c checksums
	for off := int64(0); off < size; off += partSize {
		part := md5.New()
		n := min(partSize, size-off)
		if _, err := io.Copy(io.MultiWriter(whole, part), io.NewSectionReader(r, off, n)); err != nil {
			return checksums{}, err
		}
		c.parts = append(c.parts, hex.EncodeToString(part.Sum(nil)))
	}
	c.file = hex.EncodeToString(whole.Sum(nil))
	return c, nil
}

func (d *VivoCloud) Put(ctx context.Context, dst model.Obj, s model.FileStreamer, up driver.UpdateProgress) (model.Obj, error) {
	size := s.GetSize()
	if size <= 0 {
		return nil, errEmptyFile
	}
	file, err := s.CacheFullInTempFile()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	partSize := d.partSize
	d.mu.Unlock()
	if partSize <= 0 {
		partSize = defaultPartSize
	}
	sums, err := md5Parts(file, size, partSize)
	if err != nil {
		return nil, err
	}
	up(5)

	modified := s.ModTime()
	if modified.IsZero() {
		modified = time.Now()
	}
	mimeType := s.GetMimetype()
	var pre preUploadData
	err = d.post(ctx, "/api/webdisk/upload/pre.do", map[string]any{
		"parentDirMetaId":  folderID(dst),
		"name":             s.GetName(),
		"fileSize":         size,
		"checkSum":         sums.file,
		"checkSumVersion":  "2",
		"clientCreateTime": modified.UnixMilli(),
		"width":            "",
		"height":           "",
		"metaType":         99,
		"mimeType":         mimeType,
		"duration":         "",
		"rotate":           "",
	}, &pre)
	if err != nil {
		return nil, err
	}
	metaID := string(pre.MetaID)
	if metaID == "" {
		return nil, errBadResponse
	}
	obj := &object{Object: model.Object{
		ID: metaID, Name: s.GetName(), Size: size, Modified: modified, Ctime: modified,
		HashInfo: utils.NewHashInfo(utils.MD5, sums.file),
	}}
	if pre.Name != "" {
		obj.Name = unescape.Replace(pre.Name)
	}
	if !pre.NeedUpload {
		// vivo Cloud already has this content
		up(100)
		return obj, nil
	}
	host, err := url.Parse(strings.TrimRight(pre.UploadURL, "/"))
	if err != nil || !trustedURL(host) {
		d.abort(metaID)
		return nil, errBadResponse
	}
	obj.domain = host.String()
	token, err := d.token(ctx, tokenList)
	if err != nil {
		d.abort(metaID)
		return nil, err
	}
	u := &uploader{d: d, host: host.String(), token: token.value, metaID: metaID, name: s.GetName()}
	if pre.NeedAsPart {
		err = u.parts(ctx, file, size, partSize, sums, up)
	} else {
		err = u.whole(ctx, file, size, sums.file)
	}
	if err != nil {
		d.abort(metaID)
		return nil, err
	}
	up(100)
	return obj, nil
}

// abort tells vivo Cloud to drop an unfinished upload.
func (d *VivoCloud) abort(metaID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = d.get(ctx, "/api/webdisk/upload/abort.do", url.Values{"metaId": {metaID}}, nil)
}

type uploader struct {
	d      *VivoCloud
	host   string
	token  string
	metaID string
	name   string
}

func (u *uploader) whole(ctx context.Context, r io.ReaderAt, size int64, sum string) error {
	code, err := u.send(ctx, "/api/file/webdisk/upload.do", u.name, io.NewSectionReader(r, 0, size), map[string]string{
		"x-yun-checksum": sum,
	})
	if err != nil {
		return err
	}
	return u.settle(ctx, code, "", 1, sum)
}

func (u *uploader) parts(ctx context.Context, r io.ReaderAt, size, partSize int64, sums checksums, up driver.UpdateProgress) error {
	for i, sum := range sums.parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		off := int64(i) * partSize
		n := min(partSize, size-off)
		code, err := u.send(ctx, "/api/file/webdisk/rangeUpload.do", "blob", io.NewSectionReader(r, off, n), map[string]string{
			"x-yun-checksum": sum,
			"x-yun-partidx":  strconv.Itoa(i),
			"x-yun-length":   strconv.FormatInt(n, 10),
		})
		if err != nil {
			return err
		}
		if err := u.settle(ctx, code, strconv.Itoa(i), 2, sum); err != nil {
			return err
		}
		up(5 + 90*float64(i+1)/float64(len(sums.parts)))
	}
	return u.d.post(ctx, "/api/webdisk/upload/confirmRange.do", map[string]any{
		"metaId":       u.metaID,
		"fileCheckSum": sums.file,
		"checkSumList": sums.parts,
	}, nil)
}

// settle handles the file host's answer to one upload: done, or stored and
// waiting for the checksum to be confirmed.
func (u *uploader) settle(ctx context.Context, code int, partIdx string, mode int, sum string) error {
	switch code {
	case 0, uploadDone:
		return nil
	case uploadConfirm:
		return u.d.post(ctx, "/api/webdisk/upload/confirm.do", map[string]any{
			"metaId":          u.metaID,
			"partIdx":         partIdx,
			"checkSum":        sum,
			"checkSumVersion": "2",
			"mode":            mode,
		}, nil)
	case codeNotSignedIn, codeNotSignedIn2:
		return errExpired
	}
	return &apiError{code: code}
}

// send posts one file or part as multipart form data and returns the
// answer's code.
func (u *uploader) send(ctx context.Context, path, filename string, data io.Reader, headers map[string]string) (int, error) {
	var head bytes.Buffer
	mw := multipart.NewWriter(&head)
	if _, err := mw.CreateFormFile("file", filename); err != nil {
		return 0, err
	}
	tail := "\r\n--" + mw.Boundary() + "--\r\n"
	body := io.MultiReader(bytes.NewReader(head.Bytes()), data, strings.NewReader(tail))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.host+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("x-yun-metaid", u.metaID)
	req.Header.Set("x-yun-stsToken", u.token)
	req.Header.Set("x-yun-checksumVersion", "2")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	u.d.prepare(req)
	resp, err := u.d.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	u.d.keep(resp)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, err
	}
	var e envelope
	if err := json.Unmarshal(raw, &e); err != nil {
		return 0, fmt.Errorf("vivo Cloud upload answered HTTP %d", resp.StatusCode)
	}
	return e.Code, nil
}
