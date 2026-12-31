package mcp

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/pkg/utils"
)

const maxAnalysisHashBytes = 64 << 20
const maxAnalysisHashFiles = 64

type localVerification struct {
	Hashed  int   `json:"hashed"`
	Bytes   int64 `json:"hashed_bytes"`
	Skipped int   `json:"skipped"`
	Failed  int   `json:"failed"`
}

// Only consider same-size candidates. Debit the budget before opening files,
// including failed or interrupted attempts. No digest or file body is retained.
func (s *fileScan) verifyLocalFiles(ctx context.Context, u *model.User, files []*analyzedFile) localVerification {
	var stats localVerification
	remaining := int64(maxAnalysisHashBytes)
	buf := make([]byte, 32<<10)
	for _, file := range files {
		if file.Driver != "Local" {
			continue
		}
		if ctx.Err() != nil {
			s.partial("timeout")
			stats.Skipped++
			continue
		}
		if file.Size > remaining || stats.Hashed+stats.Failed >= maxAnalysisHashFiles {
			s.partial("local_hash_limit")
			stats.Skipped++
			continue
		}
		remaining -= file.Size
		digests, ok := localDigests(ctx, u, file, buf)
		if !ok {
			s.partial("local_hash_unavailable")
			stats.Failed++
			continue
		}
		file.hashes = digests
		stats.Hashed++
		stats.Bytes += file.Size
	}
	return stats
}

func localDigests(ctx context.Context, u *model.User, f *analyzedFile, buf []byte) (fileDigests, bool) {
	var empty fileDigests
	key := identity(ctx)
	if key == nil || policy(ctx) == nil || !policy(ctx).Analyze || !policy(ctx).HashLocal {
		return empty, false
	}
	current, err := db.ActiveScopedKey(u.ID, key.ID)
	if err != nil || current.Revision != key.Revision {
		return empty, false
	}
	abs, err := u.JoinPath(f.Path)
	if err != nil || !canReadScoped(ctx, u, abs) || storageID(abs) != f.mount {
		return empty, false
	}
	storage, actual, err := op.GetStorageAndActualPath(abs)
	if err != nil || storage != op.GetSingleStorage(abs) || storage.GetStorage().Driver != "Local" || storage.GetStorage().ID != f.mount {
		return empty, false
	}
	addition, ok := storage.GetAddition().(driver.IRootPath)
	rel := filepath.FromSlash(strings.TrimPrefix(actual, "/"))
	if !ok || !filepath.IsLocal(rel) {
		return empty, false
	}
	root, err := os.OpenRoot(addition.GetRootPath())
	if err != nil {
		return empty, false
	}
	defer root.Close()
	before, err := root.Lstat(rel)
	if err != nil || !before.Mode().IsRegular() || before.Size() != f.Size || !before.ModTime().Equal(f.Modified) {
		return empty, false
	}
	file, err := root.Open(rel)
	if err != nil {
		return empty, false
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) || storageID(abs) != f.mount {
		return empty, false
	}
	h := utils.NewMultiHasher(analysisHashes[:])
	for remaining := f.Size; remaining > 0; {
		if ctx.Err() != nil {
			return empty, false
		}
		n, err := io.ReadFull(file, buf[:min(remaining, int64(len(buf)))])
		if err != nil {
			return empty, false
		}
		if _, err = h.Write(buf[:n]); err != nil {
			return empty, false
		}
		remaining -= int64(n)
	}
	after, err := root.Lstat(rel)
	if err != nil || !os.SameFile(opened, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || storage != op.GetSingleStorage(abs) || !canReadScoped(ctx, u, abs) {
		return empty, false
	}
	var digest fileDigests
	info := h.GetHashInfo()
	for i, t := range analysisHashes {
		digest[i] = info.GetHash(t)
	}
	return digest, true
}
