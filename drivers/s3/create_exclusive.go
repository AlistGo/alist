package s3

import (
	"bytes"
	"context"
	"mime"
	"net/url"
	"path"
	"strings"

	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/aws/aws-sdk-go/aws/client"
	"github.com/aws/aws-sdk-go/service/s3"
)

// A custom S3-compatible endpoint may silently ignore conditional PUT headers.
func (d *S3) CanCreateExclusive() bool {
	u, err := url.Parse(d.Endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "s3.amazonaws.com" || (strings.HasPrefix(h, "s3.") && (strings.HasSuffix(h, ".amazonaws.com") || strings.HasSuffix(h, ".amazonaws.com.cn")))
}

func (d *S3) CreateExclusive(ctx context.Context, dir model.Obj, name string, data []byte) error {
	if !d.CanCreateExclusive() || name == getPlaceholderName(d.Placeholder) || path.Base(name) != name || name == "." || name == ".." || name == "" {
		return errs.NotSupport
	}
	key := getKey(path.Join(dir.GetPath(), name), false)
	contentType := mime.TypeByExtension(path.Ext(name))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req, _ := d.client.PutObjectRequest(&s3.PutObjectInput{Bucket: &d.Bucket, Key: &key,
		Body: bytes.NewReader(data), ContentType: &contentType, StorageClass: d.resolveStorageClass()})
	req.SetContext(ctx)
	req.HTTPRequest.Header.Set("If-None-Match", "*")
	req.Retryer = client.NoOpRetryer{}
	return req.Send()
}
