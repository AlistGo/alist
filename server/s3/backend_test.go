package s3

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// mtimeRecorder is a minimal storage driver that records the modification
// time of every stream it is asked to store.
type mtimeRecorder struct {
	model.Storage
	driver.RootPath
}

var (
	recordedMu      sync.Mutex
	recordedModTime = map[string]time.Time{}
)

func (d *mtimeRecorder) Config() driver.Config {
	return driver.Config{Name: "S3MtimeRecorder", LocalSort: true, NoCache: true}
}
func (d *mtimeRecorder) GetAddition() driver.Additional { return &d.RootPath }
func (d *mtimeRecorder) Init(ctx context.Context) error { return nil }
func (d *mtimeRecorder) Drop(ctx context.Context) error { return nil }
func (d *mtimeRecorder) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	return nil, nil
}
func (d *mtimeRecorder) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	return nil, nil
}
func (d *mtimeRecorder) Put(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) error {
	if _, err := io.Copy(io.Discard, file); err != nil {
		return err
	}
	recordedMu.Lock()
	recordedModTime[file.GetName()] = file.ModTime()
	recordedMu.Unlock()
	return nil
}

func init() {
	dB, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{})
	if err != nil {
		panic("failed to connect database")
	}
	conf.Conf = conf.DefaultConfig()
	db.Init(dB)
	op.RegisterDriver(func() driver.Driver { return &mtimeRecorder{} })
}

func setupBucket(t *testing.T, name, mountPath string) {
	t.Helper()
	id, err := op.CreateStorage(context.Background(), model.Storage{
		Driver:    "S3MtimeRecorder",
		MountPath: mountPath,
		Addition:  `{"root_folder_path":"/"}`,
	})
	if err != nil {
		t.Fatalf("failed to create storage: %+v", err)
	}
	t.Cleanup(func() {
		if err := op.DeleteStorageById(context.Background(), id); err != nil {
			t.Errorf("failed to delete storage: %+v", err)
		}
	})
	buckets, err := json.Marshal([]Bucket{{Name: name, Path: mountPath}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.SaveSettingItem(&model.SettingItem{Key: conf.S3Buckets, Value: string(buckets), Type: conf.TypeText}); err != nil {
		t.Fatalf("failed to save s3 buckets setting: %+v", err)
	}
}

// TestPutObjectWithoutMtimeUsesCurrentTime is a regression test for
// https://github.com/AlistGo/alist/issues/9199: most S3 clients send no mtime
// metadata, and PutObject then handed the storage driver a zero modification
// time (0001-01-01), which drivers such as Baidu Netdisk reject.
func TestPutObjectWithoutMtimeUsesCurrentTime(t *testing.T) {
	setupBucket(t, "mtime-bucket", "/s3-mtime")
	b := newBackend()

	tests := []struct {
		name string
		meta map[string]string
	}{
		{name: "no-meta.txt", meta: map[string]string{}},
		{name: "bad-meta.txt", meta: map[string]string{"X-Amz-Meta-Mtime": "not-a-number"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := []byte("hello")
			before := time.Now().Add(-time.Second)
			_, err := b.PutObject(context.Background(), "mtime-bucket", tt.name, tt.meta, bytes.NewReader(content), int64(len(content)))
			if err != nil {
				t.Fatalf("PutObject failed: %+v", err)
			}
			recordedMu.Lock()
			got, ok := recordedModTime[tt.name]
			recordedMu.Unlock()
			if !ok {
				t.Fatalf("driver never received %s", tt.name)
			}
			if got.Before(before) || got.After(time.Now().Add(time.Second)) {
				t.Errorf("driver got modification time %v, want about the upload time", got)
			}
		})
	}
}

func TestPutObjectKeepsClientMtime(t *testing.T) {
	setupBucket(t, "mtime-bucket-2", "/s3-mtime-2")
	b := newBackend()

	want := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	for _, key := range []string{"X-Amz-Meta-Mtime", "mtime"} {
		name := "client-" + key + ".txt"
		content := []byte("hello")
		meta := map[string]string{key: "1714979289"}
		_, err := b.PutObject(context.Background(), "mtime-bucket-2", name, meta, bytes.NewReader(content), int64(len(content)))
		if err != nil {
			t.Fatalf("PutObject failed: %+v", err)
		}
		recordedMu.Lock()
		got := recordedModTime[name]
		recordedMu.Unlock()
		if !got.Equal(want) {
			t.Errorf("%s: driver got modification time %v, want %v", key, got, want)
		}
	}
}
