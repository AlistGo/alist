package guangyapan_open

import (
	"context"
	"errors"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	gy "github.com/okatu-loli/go-guangyapan-open"
)

func (d *GuangYaPanOpen) Put(ctx context.Context, dst model.Obj, file model.FileStreamer, up driver.UpdateProgress) (model.Obj, error) {
	if d.Config().NoUpload {
		return nil, errs.UploadNotSupported
	}
	if file == nil || file.GetSize() < 0 {
		return nil, errors.New("guangyapan open: known file size required")
	}
	if file.GetName() == "" {
		return nil, errs.InvalidName
	}
	// The API cannot remove an old file. Avoid AList's rename/delete overwrite strategy.
	conflict := errors.New("guangyapan open: overwriting existing files is unsupported")
	if file.GetExist() != nil {
		return nil, conflict
	}
	key := [2]string{dst.GetID(), strings.ToLower(file.GetName())}
	if _, busy := d.uploads.LoadOrStore(key, struct{}{}); busy {
		return nil, conflict
	}
	defer d.uploads.Delete(key)
	// Bypass the directory cache before creating a new remote task.
	items, err := d.list(ctx, dst.GetID())
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if strings.EqualFold(item.Name, file.GetName()) {
			return nil, conflict
		}
	}

	res := gy.Resource{FileSize: uint64(file.GetSize()), MD5: file.GetHash().GetHash(utils.MD5)}
	f, err := d.client.Upload.Upload(ctx, dst.GetID(), file.GetName(), res, func(ctx context.Context, t *gy.UploadTicket) error {
		return transferOSS(ctx, t, driver.NewLimitedUploadStream(ctx, file), file.GetSize(), up)
	})
	if err != nil {
		return nil, translate(err)
	}
	if up != nil {
		up(100)
	}
	return object(*f), nil
}

// Accept only public Aliyun OSS endpoints. The numeric provider mapping is not documented.
func ossEndpoint(t *gy.UploadTicket) (string, error) {
	raw := t.EndPoint
	if raw == "" {
		raw = t.FullEndPoint
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return "", errors.New("guangyapan open: invalid storage endpoint")
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), t.BucketName+".")
	region, ok := strings.CutSuffix(host, ".aliyuncs.com")
	if !ok || !strings.HasPrefix(region, "oss-") || strings.Contains(region, ".") || strings.HasSuffix(region, "-internal") {
		return "", errors.New("guangyapan open: unsupported object storage provider")
	}
	return "https://" + host, nil
}

func transferOSS(ctx context.Context, t *gy.UploadTicket, r io.Reader, size int64, up driver.UpdateProgress, extra ...oss.ClientOption) error {
	if t.ObjectPath == "" || t.BucketName == "" || t.Creds.AccessKeyID == "" || t.Creds.SecretAccessKey == "" || t.Creds.SessionToken == "" || t.Callback == "" || t.CallbackVar == "" {
		return errors.New("guangyapan open: incomplete upload credentials or callbacks")
	}
	endpoint, err := ossEndpoint(t)
	if err != nil {
		return err
	}
	opts := []oss.ClientOption{oss.SecurityToken(t.Creds.SessionToken)}
	client, err := oss.New(endpoint, t.Creds.AccessKeyID, t.Creds.SecretAccessKey, append(opts, extra...)...)
	if err != nil {
		return err
	}
	bucket, err := client.Bucket(t.BucketName)
	if err != nil {
		return err
	}
	complete := []oss.Option{oss.WithContext(ctx), oss.Callback(t.Callback), oss.CallbackVar(t.CallbackVar)}
	if size == 0 {
		return bucket.PutObject(t.ObjectPath, strings.NewReader(""), complete...)
	}

	const mib int64 = 1024 * 1024
	// Keep the number of parts within OSS's 10,000 part limit.
	partSize := max(8*mib, (1 + (size-1)/10000))
	if partSize > 5*1024*mib {
		return errors.New("guangyapan open: file exceeds OSS multipart limits")
	}
	upload, err := bucket.InitiateMultipartUpload(t.ObjectPath, oss.Sequential(), oss.WithContext(ctx))
	if err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_ = bucket.AbortMultipartUpload(upload, oss.WithContext(cleanup))
		}
	}()
	var parts []oss.UploadPart
	for sent := int64(0); sent < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(size-sent, partSize)
		part, err := bucket.UploadPart(upload, io.LimitReader(r, n), n, len(parts)+1, oss.WithContext(ctx))
		if err != nil {
			return err
		}
		parts = append(parts, part)
		sent += n
		if up != nil {
			up(99 * float64(sent) / float64(size))
		}
	}
	_, err = bucket.CompleteMultipartUpload(upload, parts, complete...)
	completed = err == nil
	return err
}

var _ driver.PutResult = (*GuangYaPanOpen)(nil)
