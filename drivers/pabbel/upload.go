package pabbel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
)

// Pabbel's multipart protocol uses 15 MiB parts numbered from 1.
const partSize int64 = 15 << 20

type upload struct {
	ID   string   `json:"uploadId"`
	Key  string   `json:"key"`
	URLs []string `json:"presignedUrls"`
}

type part struct {
	Number int    `json:"partNumber"`
	ETag   string `json:"eTag"`
}

func (d *Drive) Put(ctx context.Context, dir model.Obj, file model.FileStreamer, up driver.UpdateProgress) error {
	if file.GetExist() != nil {
		return errors.New("Pabbel Drive file already exists; choose a different name")
	}
	if err := utils.ValidateNameComponent(file.GetName()); err != nil {
		return err
	}
	parent, err := folderID(dir.GetID())
	if err != nil {
		return err
	}
	size := file.GetSize()
	if size < 0 {
		return errors.New("Pabbel Drive upload requires a known file size")
	}
	mime := file.GetMimetype()
	if mime == "" {
		mime = "application/octet-stream"
	}
	var u upload
	start := params{"filename": file.GetName(), "contentType": mime, "size": size, "parentId": parent}
	if err = d.api(ctx, http.MethodPost, "/api/upload/init", start, &u); err != nil {
		return err
	}
	if u.ID == "" || u.Key == "" {
		return errors.New("missing Pabbel Drive multipart upload details")
	}
	done := false
	defer func() {
		if done {
			return
		}
		// Cancel the remote multipart session even if the caller cancelled.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = d.api(cleanup, http.MethodDelete, "/api/upload/init", params{"uploadId": u.ID, "key": u.Key, "parentId": parent}, nil)
	}()
	count := size / partSize
	if size%partSize != 0 {
		count++
	}
	if int64(len(u.URLs)) < count {
		return errors.New("missing Pabbel Drive part URLs")
	}
	parts := make([]part, 0, count)
	reader := driver.NewLimitedUploadStream(ctx, file)
	for i := int64(0); i < count; i++ {
		n := min(partSize, size-i*partSize)
		tag, err := uploadPart(ctx, u.URLs[i], mime, reader, n)
		if err != nil {
			return fmt.Errorf("Pabbel Drive part %d: %w", i+1, err)
		}
		parts = append(parts, part{Number: int(i + 1), ETag: tag})
		if up != nil {
			up(99 * float64(i*partSize+n) / float64(size))
		}
	}
	finish := params{"uploadId": u.ID, "key": u.Key, "parts": parts, "filename": file.GetName(), "parentId": parent, "size": size, "mimeType": mime}
	if err = d.api(ctx, http.MethodPost, "/api/upload/complete", finish, nil); err != nil {
		return err
	}
	done = true
	if up != nil {
		up(100)
	}
	return nil
}

func uploadPart(ctx context.Context, rawURL, mime string, reader io.Reader, n int64) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return "", errors.New("invalid signed upload URL")
	}
	chunk := &io.LimitedReader{R: reader, N: n}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, rawURL, chunk)
	if err != nil {
		return "", errors.New("invalid signed upload request")
	}
	req.ContentLength = n
	req.Header.Set("Content-Type", mime)
	// Use a separate client without account cookies or redirects. Never
	// surface the signed query string in a transport error.
	client := http.Client{CheckRedirect: noRedirect, Timeout: 15 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("upload request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if chunk.N != 0 {
		return "", io.ErrUnexpectedEOF
	}
	tag := strings.Trim(resp.Header.Get("ETag"), `"`)
	if tag == "" {
		return "", errors.New("missing ETag")
	}
	return tag, nil
}
