package micloud

import (
	"cmp"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/stream"
	"golang.org/x/sync/errgroup"
)

const blockSize = 4 << 20

var errEmptyFile = errors.New("MiCloud does not support zero-byte files")

type blockInfo struct {
	SHA1 string `json:"sha1"`
	MD5  string `json:"md5"`
	Size int64  `json:"size"`
}

// Compute both file and block checksums while AList spools a nonseekable
// upload. The boundaries depend on bytes written, not on source read sizes.
type checksums struct {
	ctx            context.Context
	file, part, md hash.Hash
	size, partial  int64
	blocks         []blockInfo
}

func (c *checksums) finishBlock() {
	if c.partial == 0 {
		return
	}
	c.blocks = append(c.blocks, blockInfo{
		SHA1: hex.EncodeToString(c.part.Sum(nil)), MD5: hex.EncodeToString(c.md.Sum(nil)), Size: c.partial,
	})
	c.partial = 0
	c.part.Reset()
	c.md.Reset()
}

func (c *checksums) Write(data []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n := len(data)
	c.file.Write(data)
	c.size += int64(n)
	for len(data) > 0 {
		m := min(blockSize-int(c.partial), len(data))
		c.part.Write(data[:m])
		c.md.Write(data[:m])
		c.partial += int64(m)
		data = data[m:]
		if c.partial == blockSize {
			c.finishBlock()
		}
	}
	return n, nil
}

type uploadPlan struct {
	Exists   bool
	ID       json.Number
	UploadID string
	KSS      struct {
		Nodes    []string `json:"node_urls"`
		FileMeta string   `json:"file_meta"`
		Blocks   []struct {
			Exists    int    `json:"is_existed"`
			BlockMeta string `json:"block_meta"`
			Commit    string `json:"commit_meta"`
		} `json:"block_metas"`
	}
}

type receipt struct {
	Commit string `json:"commit_meta"`
}

func (d *MiCloud) Put(ctx context.Context, dst model.Obj, file model.FileStreamer, up driver.UpdateProgress) (model.Obj, error) {
	s := d.session()
	if !dst.IsDir() {
		return nil, errs.NotFolder
	}
	if err := checkName(file.GetName()); err != nil {
		return nil, err
	}
	if file.GetSize() == 0 {
		return nil, errEmptyFile
	}
	if s == nil {
		return nil, errInvalidSession
	}
	ctx, cancel := s.bind(ctx)
	defer cancel()
	if up == nil {
		up = func(float64) {}
	}
	sums := &checksums{ctx: ctx, file: sha1.New(), part: sha1.New(), md: md5.New()}
	var hashes io.Writer = sums
	if file.GetSize() > 0 {
		hashes = io.MultiWriter(sums, driver.NewProgress(file.GetSize(), model.UpdateProgressWithRange(up, 0, 50)))
	}
	cache, err := stream.CacheFullInTempFileAndWriter(file, hashes)
	if err != nil {
		return nil, err
	}
	if sums.size == 0 {
		return nil, errEmptyFile
	}
	sums.finishBlock()
	now := time.Now()
	data, err := json.Marshal(map[string]any{
		"parentId": dst.GetID(), "fileName": file.GetName(), "size": sums.size,
		"mimeType": cmp.Or(file.GetMimetype(), "application/octet-stream"), "channel": "WEB",
		"localCreateTime": cmp.Or(file.CreateTime(), now).UnixMilli(), "localModifyTime": cmp.Or(file.ModTime(), now).UnixMilli(),
		"sha1": hex.EncodeToString(sums.file.Sum(nil)), "exifInfo": struct{}{},
	})
	if err != nil {
		return nil, err
	}
	kss, err := json.Marshal(map[string]any{"block_infos": sums.blocks, "splitSize": blockSize})
	if err != nil {
		return nil, err
	}
	var plan uploadPlan
	form := url.Values{"data": {string(data)}, "kss": {string(kss)}, "temp": {"false"}, "isClientUploadThumbnail": {"false"}}
	if err := s.request(ctx, driveAPI+"files/create", form, &plan); err != nil {
		return nil, err
	}
	if !plan.Exists {
		receipts, err := s.uploadBlocks(ctx, cache, sums, plan, up)
		if err != nil {
			return nil, err
		}
		commits, err := json.Marshal(receipts)
		if err != nil {
			return nil, err
		}
		var res struct{ ID json.Number }
		err = s.request(ctx, driveAPI+"files/commit", url.Values{
			"uploadId": {plan.UploadID}, "parentId": {dst.GetID()}, "file_meta": {plan.KSS.FileMeta},
			"commit_metas": {string(commits)}, "temp": {"false"}, "isClientUploadThumbnail": {"false"},
		}, &res)
		if err != nil {
			return nil, err
		}
		plan.ID = res.ID
	}
	if plan.ID == "" {
		return nil, errInvalidResponse
	}
	up(100)
	// The server can rename a conflicting upload. Use authoritative metadata
	// or let AList invalidate its cache if the new file isn't visible yet.
	if data, err := s.file(ctx, plan.ID.String()); err == nil {
		if obj, err := data.obj(); err == nil {
			return obj, nil
		}
	}
	return nil, s.lifetime.Err()
}

func (s *driveSession) uploadBlocks(ctx context.Context, cache io.ReaderAt, sums *checksums, plan uploadPlan, up driver.UpdateProgress) ([]receipt, error) {
	kss := plan.KSS
	if plan.UploadID == "" || len(kss.Nodes) == 0 || kss.FileMeta == "" || len(kss.Blocks) != len(sums.blocks) {
		return nil, errInvalidResponse
	}
	group, worker := errgroup.WithContext(ctx)
	group.SetLimit(max(1, min(16, s.concurrency)))
	results := make([]receipt, len(kss.Blocks))
	var mu sync.Mutex
	var uploaded int64
	for i, block := range kss.Blocks {
		if worker.Err() != nil {
			break
		}
		group.Go(func() error {
			if err := worker.Err(); err != nil {
				return err
			}
			size := sums.blocks[i].Size
			result := receipt{Commit: block.Commit}
			if block.Exists != 1 {
				body := io.NewSectionReader(cache, int64(i)*blockSize, size)
				var err error
				result, err = s.uploadBlock(worker, kss.Nodes[0], kss.FileMeta, block.BlockMeta, body)
				if err != nil {
					return err
				}
			}
			if result.Commit == "" {
				return errInvalidResponse
			}
			results[i] = result // The server requires original block order.
			mu.Lock()
			uploaded += size
			up(50 + 49*float64(uploaded)/float64(sums.size))
			mu.Unlock()
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return results, ctx.Err()
}

func (s *driveSession) uploadBlock(ctx context.Context, node, fileMeta, blockMeta string, body *io.SectionReader) (receipt, error) {
	u, err := url.Parse(node)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || blockMeta == "" {
		return receipt{}, errInvalidResponse
	}
	endpoint := strings.TrimRight(node, "/") + "/upload_block_chunk?chunk_pos=0&&file_meta=" + url.QueryEscape(fileMeta) + "&block_meta=" + url.QueryEscape(blockMeta)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, driver.NewLimitedUploadStream(ctx, body))
	if err != nil {
		return receipt{}, errInvalidResponse
	}
	req.ContentLength = body.Size()
	req.Header.Set("Content-Type", "application/octet-stream")
	// KSS authenticates with per-block metadata. Never send account cookies.
	resp, err := send(s.client, req)
	if err != nil {
		return receipt{}, err
	}
	var outcome struct {
		Stat string
		receipt
	}
	if err := readJSON(resp, &outcome); err != nil {
		return receipt{}, err
	}
	if outcome.Stat != "BLOCK_COMPLETED" {
		return receipt{}, errors.New("MiCloud rejected upload block")
	}
	return outcome.receipt, nil
}
