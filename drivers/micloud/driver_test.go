package micloud

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/stream"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mockDrive(rt mockTransport) *MiCloud {
	d := &MiCloud{}
	d.active = &driveSession{owner: d, client: &http.Client{Transport: rt}, lifetime: context.Background(), concurrency: 2}
	d.UserID, d.ServiceToken = "7", "assigned"
	d.UploadConcurrency = 2
	return d
}

func TestListLinkRename(t *testing.T) {
	dir := &model.Object{ID: "0", IsFolder: true}
	d := mockDrive(func(r *http.Request) *http.Response {
		require.Contains(t, r.Header.Get("Cookie"), "userId=7")
		require.Contains(t, r.Header.Get("Cookie"), "serviceToken=assigned")
		switch r.URL.Path {
		case driveAPI + "folders/children":
			require.Equal(t, "0", r.URL.Query().Get("parentId"))
			if r.URL.Query().Get("pageNo") == "1" {
				return response(200, `{"code":0,"data":{"records":[{"id":42,"type":"folder","name":"A"}],"hasMore":true}}`)
			}
			require.Equal(t, "2", r.URL.Query().Get("pageNo"))
			return response(200, `{"code":0,"data":{"records":[{"id":"123456789012345678","name":"hello.txt","type":"doc","sha1":"abc","createTime":10000,"modifyTime":11000}]}}`)
		case driveAPI + "files/123456789012345678":
			return response(200, fmt.Sprintf(`{"code":0,"data":{"storage":{"downloadUrl":"https://cdn.example/1","expireAt":%d}}}`, time.Now().Add(time.Hour).UnixMilli()))
		case driveAPI + "records/rename":
			require.Equal(t, "WEB", r.PostFormValue("channel"))
			if r.PostFormValue("newName") == "a" {
				return response(200, `{"code":11005}`)
			}
			return response(200, `{"code":0}`)
		default:
			t.Fatalf("unexpected %s", r.URL)
		}
		return nil
	})
	ctx := t.Context()
	items, err := d.List(ctx, dir, model.ListArgs{})
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.True(t, items[0].IsDir())
	f := items[1]
	require.Equal(t, "abc", f.GetHash().GetHash(utils.SHA1))
	require.EqualValues(t, 11000, f.ModTime().UnixMilli())
	link, err := d.Link(ctx, f, model.LinkArgs{})
	require.NoError(t, err)
	require.Equal(t, "https://cdn.example/1", link.URL)
	require.Empty(t, link.Header)
	require.InDelta(t, 50*time.Minute, *link.Expiration, float64(time.Second))
	moved, err := d.Rename(ctx, f, "new.txt")
	require.NoError(t, err)
	require.Equal(t, "hello.txt", f.GetName())
	require.Equal(t, "new.txt", moved.GetName())
	_, err = d.Rename(ctx, f, "a")
	require.ErrorIs(t, err, errConflict)
	_, err = d.Move(ctx, f, dir)
	require.ErrorIs(t, err, errConflict)
	_, err = d.Link(ctx, dir, model.LinkArgs{})
	require.ErrorIs(t, err, errs.NotFile)
	for _, name := range []string{"..", " leading", "a:b", "a\nb", strings.Repeat("云", 128)} {
		require.Error(t, checkName(name))
	}
}

func TestSuccessfulWriteDoesNotReplayOnInvalidCookie(t *testing.T) {
	for _, cookie := range []string{"userId=other", "serviceToken="} {
		calls := 0
		d := mockDrive(func(r *http.Request) *http.Response {
			calls++
			require.Equal(t, driveAPI+"records/rename", r.URL.Path)
			return response(200, `{"code":0}`, cookie)
		})
		_, err := d.Rename(t.Context(), &model.Object{ID: "1", Name: "old.txt"}, "new.txt")
		require.ErrorIs(t, err, errInvalidResponse)
		require.Equal(t, 1, calls)
		require.Equal(t, "assigned", d.ServiceToken)
	}
}

func TestFileManagementChecksIndividualTasks(t *testing.T) {
	var action string
	d := mockDrive(func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case driveAPI + "folders/children":
			return response(200, `{"code":0,"data":{"records":[]}}`)
		case driveAPI + "records/filemanager":
			action = r.PostFormValue("operateType")
			expected := `[{"id":"12","type":"doc","parentId":"9"}]`
			if action == "DELETE" {
				expected = `[{"id":"12","type":"doc"}]`
			}
			require.JSONEq(t, expected, r.PostFormValue("operateRecords"))
			return response(200, `{"code":0,"data":{"taskId":"abc+123","interval":100}}`)
		case driveAPI + "records/taskquery":
			require.Equal(t, "abc+123", r.URL.Query().Get("taskId"))
			if action == "COPY" {
				return response(200, `{"code":0,"data":{"status":"SUCCESS","failedRecords":[{"errCode":11005}]}}`)
			}
			return response(200, `{"code":0,"data":{"status":"SUCCESS"}}`)
		default:
			t.Fatalf("unexpected %s", r.URL)
		}
		return nil
	})
	ctx := t.Context()
	obj := model.WrapObjStorageClass(&object{kind: "doc", Object: model.Object{ID: "12", Name: "a.txt"}}, "test")
	dst := &model.Object{ID: "9", IsFolder: true}
	_, err := d.Copy(ctx, obj, dst)
	require.ErrorIs(t, err, errConflict)
	moved, err := d.Move(ctx, obj, dst)
	require.NoError(t, err)
	require.Equal(t, "MOVE", action)
	require.Equal(t, "12", moved.GetID())
	require.NoError(t, d.Remove(ctx, obj))
	require.Equal(t, "DELETE", action)
}

func uploadSource(data []byte) *stream.FileStream {
	return &stream.FileStream{Obj: &model.Object{Name: "test.bin", Size: int64(len(data))}, Reader: model.NewNopMFile(bytes.NewReader(data))}
}

func TestBlockUpload(t *testing.T) {
	data := append(bytes.Repeat([]byte("a"), blockSize), 0x42)
	dst := &model.Object{ID: "0", IsFolder: true}
	for _, mode := range []string{"blocks", "deduplicated", "failure"} {
		t.Run(mode, func(t *testing.T) {
			committed := false
			d := mockDrive(func(r *http.Request) *http.Response {
				switch r.URL.Path {
				case driveAPI + "files/create":
					var input struct {
						Blocks []blockInfo `json:"block_infos"`
						Split  int         `json:"splitSize"`
					}
					require.NoError(t, json.Unmarshal([]byte(r.PostFormValue("kss")), &input))
					require.Len(t, input.Blocks, 2)
					require.Equal(t, blockSize, input.Split)
					require.Equal(t, utils.HashData(utils.SHA1, data[:blockSize]), input.Blocks[0].SHA1)
					require.Equal(t, utils.HashData(utils.MD5, data[blockSize:]), input.Blocks[1].MD5)
					require.Contains(t, r.PostFormValue("data"), utils.HashData(utils.SHA1, data))
					if mode == "deduplicated" {
						return response(200, `{"code":0,"data":{"exists":true,"id":"56"}}`)
					}
					return response(200, `{"code":0,"data":{"uploadId":"a","kss":{"file_meta":"abc+def","node_urls":["https://kss.example/node"],"block_metas":[{"block_meta":"first"},{"block_meta":"last"}]}}}`)
				case "/node/upload_block_chunk":
					assert.Empty(t, r.Header.Get("Cookie"))
					assert.Equal(t, "abc+def", r.URL.Query().Get("file_meta"))
					assert.Contains(t, r.URL.RawQuery, "chunk_pos=0&&")
					if mode == "failure" {
						return response(200, `{"stat":"ERR_BLOCK_CORRUPTED"}`)
					}
					b, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					key := r.URL.Query().Get("block_meta")
					if key == "first" {
						assert.True(t, bytes.Equal(data[:blockSize], b))
					} else {
						assert.Equal(t, data[blockSize:], b)
					}
					return response(200, fmt.Sprintf(`{"stat":"BLOCK_COMPLETED","commit_meta":"%s-ok"}`, key))
				case driveAPI + "files/commit":
					require.JSONEq(t, `[{"commit_meta":"first-ok"},{"commit_meta":"last-ok"}]`, r.PostFormValue("commit_metas"))
					committed = true
					return response(200, `{"code":0,"data":{"id":56}}`)
				case driveAPI + "files/56":
					return response(200, `{"code":0,"data":{"id":"56","type":"other","name":"test.bin"}}`)
				default:
					t.Errorf("unexpected %s", r.URL)
					return response(500, "")
				}
			})
			var last float64
			obj, err := d.Put(t.Context(), dst, uploadSource(data), func(p float64) {
				assert.GreaterOrEqual(t, p, last)
				last = p
			})
			require.Equal(t, mode == "blocks", committed)
			if mode == "failure" {
				require.Error(t, err)
				require.Less(t, last, 100.0)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "56", obj.GetID())
			require.Equal(t, 100.0, last)
		})
	}
	_, err := new(MiCloud).Put(t.Context(), dst, uploadSource(nil), nil)
	require.ErrorIs(t, err, errEmptyFile)
}

// Switch accounts while an upload is stalled in the storage node. Even a
// late success from that node must never trigger commit under the new account.
func TestDropCancelsOldUpload(t *testing.T) {
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	fakeLogin(t, func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/pass/serviceLogin":
			id, _ := r.Cookie("userId")
			return response(200, fmt.Sprintf(`{"code":0,"securityStatus":0,"location":"https://i.mi.com/sts?user=%s"}`, id.Value))
		case "/sts":
			return response(302, "", "userId="+r.URL.Query().Get("user"), "serviceToken=service")
		case driveAPI + "files/create":
			assert.Contains(t, r.Header.Get("Cookie"), "userId=1")
			return response(200, `{"code":0,"data":{"uploadId":"u","kss":{"file_meta":"m","node_urls":["https://kss.example"],"block_metas":[{"block_meta":"b"}]}}}`)
		case "/upload_block_chunk":
			started <- r.Context()
			<-release
			return response(200, `{"stat":"BLOCK_COMPLETED","commit_meta":"old"}`)
		case driveAPI + "folders/children":
			assert.Contains(t, r.Header.Get("Cookie"), "userId=2")
			return response(200, `{"code":0,"data":{"records":[]}}`)
		default:
			t.Errorf("unexpected request after account change: %s", r.URL.Path)
			return response(500, "")
		}
	})
	ctx := t.Context()
	d := &MiCloud{}
	d.UserID, d.PassToken = "1", "first"
	require.NoError(t, d.Init(ctx))
	defer d.Drop(context.Background())
	old := d.session()
	dst := &model.Object{ID: "0", IsFolder: true}
	result := make(chan error, 1)
	go func() {
		_, err := d.Put(ctx, dst, uploadSource([]byte("private")), nil)
		result <- err
	}()
	var inFlight context.Context
	select {
	case inFlight = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upload did not start")
	}
	require.NoError(t, d.Drop(ctx))
	select {
	case <-inFlight.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("old request was not canceled")
	}
	d.UserID, d.PassToken = "2", "second"
	require.NoError(t, d.Init(ctx))
	close(release)
	require.ErrorIs(t, <-result, context.Canceled)
	require.ErrorIs(t, old.renew(ctx, Credentials{ServiceToken: "service"}, Credentials{ServiceToken: "late-token"}, nil), context.Canceled)
	require.Equal(t, "service", d.ServiceToken)
	_, err := d.List(ctx, dst, model.ListArgs{})
	require.NoError(t, err)
}
