package azure_blob

import (
	"bytes"
	"context"
	"errors"
	"path"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/alist-org/alist/v3/internal/model"
)

func (d *AzureBlob) CanCreateExclusive() bool { return d.containerClient != nil }
func (d *AzureBlob) SupportsExclusiveFile(name string, size int64) bool {
	return size >= 0 && size <= 16<<20 && name != "" && name != "." && !strings.HasSuffix(name, ".") && !strings.ContainsAny(name, "/\\\x00") && len(name) <= 255
}

// One conditional Put Blob. No staging, overwrite fallback or cleanup on conflict.
func (d *AzureBlob) CreateExclusive(ctx context.Context, dir model.Obj, name string, data []byte) error {
	if !d.CanCreateExclusive() || !dir.IsDir() || !d.SupportsExclusiveFile(name, int64(len(data))) {
		return errors.New("invalid Azure Blob target")
	}
	prefix := strings.TrimSuffix(dir.GetPath(), "/")
	if prefix != "" && (path.Clean(prefix) != prefix || prefix == "." || prefix == ".." || strings.HasPrefix(prefix, "../") || strings.HasPrefix(prefix, "/")) {
		return errors.New("invalid Azure Blob prefix")
	}
	target := d.containerClient.NewBlockBlobClient(path.Join(prefix, name))
	star := azcore.ETag("*")
	_, err := target.Upload(ctx, streaming.NopCloser(bytes.NewReader(data)), &blockblob.UploadOptions{AccessConditions: &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfNoneMatch: &star}}})
	return err
}
