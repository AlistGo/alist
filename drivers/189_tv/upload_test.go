package _189_tv_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/stream"
)

type cancelDuringHashFile struct {
	model.File
	cancel context.CancelFunc
	reads  int
}

func (f *cancelDuringHashFile) Read(p []byte) (int, error) {
	f.reads++
	if len(p) > 64 {
		p = p[:64]
	}
	n, err := f.File.Read(p)
	if f.reads == 1 {
		f.cancel()
	}
	return n, err
}

// Cancellation must stop the hash pass before another source read, both for an
// existing local file and while caching a non-seekable upload source.
func TestUploadCancellationStopsHashing(t *testing.T) {
	for _, cached := range []bool{false, true} {
		name := "stream"
		if cached {
			name = "cached-file"
		}
		t.Run(name, func(t *testing.T) {
			s := setup(t)
			conf.Conf.TempDir = t.TempDir()
			_, d, err := create(t, `{"access_token":"tv-token"}`)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			payload := bytes.Repeat([]byte("hash-cancellation"), 64)
			source := &cancelDuringHashFile{File: model.NewNopMFile(bytes.NewReader(payload)), cancel: cancel}
			var reader io.Reader = source
			if !cached {
				reader = struct{ io.Reader }{source}
			}
			input := &stream.FileStream{Ctx: ctx, Obj: &model.Object{Name: "cancel.txt", Size: int64(len(payload))}, Reader: reader}
			defer input.Close()
			_, err = d.(driver.PutResult).Put(ctx, &model.Object{ID: "-11", IsFolder: true}, input, func(float64) {})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled hash: %v", err)
			}
			if source.reads != 1 {
				t.Fatalf("source read %d times after cancellation during its first read", source.reads)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.uploadMD5 != "" || len(s.uploaded) != 0 || s.committed {
				t.Fatal("canceled hash created or committed an upload")
			}
		})
	}
}
