package webdav

import (
	"context"
	"encoding/json"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/alist-org/alist/v3/drivers/local"
	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/server/common"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const allPermissions = 1<<common.PermRemove | 1<<common.PermCopy | 1<<common.PermMove | 1<<common.PermRename | 1<<common.PermWebdavManage

// noCopyDriver is a local storage that can't copy files by itself.
type noCopyDriver struct{ local.Local }

func (*noCopyDriver) Config() driver.Config {
	return driver.Config{Name: "NoCopy", OnlyLocal: true, LocalSort: true, NoCache: true, DefaultRoot: "/"}
}

func (*noCopyDriver) Copy(context.Context, model.Obj, model.Obj) error {
	return errs.NotSupport
}

func TestCopyMove(t *testing.T) {
	op.RegisterDriver(func() driver.Driver { return &noCopyDriver{} })
	old := conf.Conf
	conf.Conf = conf.DefaultConfig()
	conf.Conf.TempDir = t.TempDir()
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := database.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	db.Init(database)
	t.Cleanup(func() {
		op.ClearRoleCache()
		_ = sqlDB.Close()
		conf.Conf = old
	})

	// An empty content stands for a directory.
	type files map[string]string
	for _, tc := range []struct {
		name       string
		driver     string
		method     string
		src, dst   string
		overwrite  string
		depth      string
		permission int32
		files      files
		status     int
		want       files
	}{
		{
			name: "copy to a new name", method: "COPY", src: "a.txt", dst: "b.txt",
			files: files{"a.txt": "a"}, status: http.StatusCreated,
			want: files{"a.txt": "a", "b.txt": "a"},
		},
		{
			name: "copy to another directory", method: "COPY", src: "a.txt", dst: "x/a.txt",
			files: files{"a.txt": "a", "x": ""}, status: http.StatusCreated,
			want: files{"a.txt": "a", "x": "", "x/a.txt": "a"},
		},
		{
			name: "copy to another directory and name", method: "COPY", src: "a.txt", dst: "x/b.txt",
			files: files{"a.txt": "a", "x": ""}, status: http.StatusCreated,
			want: files{"a.txt": "a", "x": "", "x/b.txt": "a"},
		},
		{
			name: "copy next to a file with the old name", method: "COPY", src: "a.txt", dst: "x/b.txt",
			files: files{"a.txt": "a", "x": "", "x/a.txt": "other"}, status: http.StatusCreated,
			want: files{"a.txt": "a", "x": "", "x/a.txt": "other", "x/b.txt": "a"},
		},
		{
			name: "copy in a storage that can't copy", driver: "NoCopy", method: "COPY", src: "a.txt", dst: "x/b.txt",
			files: files{"a.txt": "a", "x": ""}, status: http.StatusCreated,
			want: files{"a.txt": "a", "x": "", "x/b.txt": "a"},
		},
		{
			name: "copy over a file", method: "COPY", src: "a.txt", dst: "b.txt",
			files: files{"a.txt": "a", "b.txt": "other"}, status: http.StatusNoContent,
			want: files{"a.txt": "a", "b.txt": "a"},
		},
		{
			name: "copy without overwriting", method: "COPY", src: "a.txt", dst: "x/a.txt", overwrite: "F",
			files: files{"a.txt": "a", "x": "", "x/a.txt": "other"}, status: http.StatusPreconditionFailed,
			want: files{"a.txt": "a", "x": "", "x/a.txt": "other"},
		},
		{
			name: "copy over a file without the permission to remove it", method: "COPY", src: "a.txt", dst: "x/a.txt",
			permission: allPermissions &^ (1 << common.PermRemove),
			files:      files{"a.txt": "a", "x": "", "x/a.txt": "other"}, status: http.StatusForbidden,
			want: files{"a.txt": "a", "x": "", "x/a.txt": "other"},
		},
		{
			name: "copy into a missing directory", method: "COPY", src: "a.txt", dst: "x/a.txt",
			files: files{"a.txt": "a"}, status: http.StatusConflict,
			want: files{"a.txt": "a"},
		},
		{
			name: "copy a missing file", method: "COPY", src: "a.txt", dst: "b.txt",
			files: files{"b.txt": "other"}, status: http.StatusNotFound,
			want: files{"b.txt": "other"},
		},
		{
			name: "copy a directory to a new name", method: "COPY", src: "d", dst: "e",
			files: files{"d": "", "d/a.txt": "a", "d/s": "", "d/s/b.txt": "b"}, status: http.StatusCreated,
			want: files{
				"d": "", "d/a.txt": "a", "d/s": "", "d/s/b.txt": "b",
				"e": "", "e/a.txt": "a", "e/s": "", "e/s/b.txt": "b",
			},
		},
		{
			name: "copy a directory over another", method: "COPY", src: "d", dst: "x/d",
			files: files{"d": "", "d/a.txt": "a", "x": "", "x/d": "", "x/d/b.txt": "other"}, status: http.StatusNoContent,
			want: files{"d": "", "d/a.txt": "a", "x": "", "x/d": "", "x/d/a.txt": "a"},
		},
		{
			name: "copy a directory without its content", method: "COPY", src: "d", dst: "e", depth: "0",
			files: files{"d": "", "d/a.txt": "a"}, status: http.StatusCreated,
			want: files{"d": "", "d/a.txt": "a", "e": ""},
		},
		{
			name: "copy a directory into itself", method: "COPY", src: "d", dst: "d/e",
			files: files{"d": "", "d/a.txt": "a"}, status: http.StatusForbidden,
			want: files{"d": "", "d/a.txt": "a"},
		},
		{
			name: "copy over the directory of the source", method: "COPY", src: "d/a.txt", dst: "d",
			files: files{"d": "", "d/a.txt": "a"}, status: http.StatusForbidden,
			want: files{"d": "", "d/a.txt": "a"},
		},
		{
			name: "move to a new name", method: "MOVE", src: "a.txt", dst: "b.txt",
			files: files{"a.txt": "a"}, status: http.StatusCreated,
			want: files{"b.txt": "a"},
		},
		{
			name: "move to a name in another case", method: "MOVE", src: "a.txt", dst: "A.txt",
			files: files{"a.txt": "a"}, status: http.StatusCreated,
			want: files{"A.txt": "a"},
		},
		{
			name: "move to another directory and name", method: "MOVE", src: "a.txt", dst: "x/b.txt",
			files: files{"a.txt": "a", "x": ""}, status: http.StatusCreated,
			want: files{"x": "", "x/b.txt": "a"},
		},
		{
			name: "move next to a file with the old name", method: "MOVE", src: "a.txt", dst: "x/b.txt",
			files: files{"a.txt": "a", "x": "", "x/a.txt": "other"}, status: http.StatusCreated,
			want: files{"x": "", "x/a.txt": "other", "x/b.txt": "a"},
		},
		{
			name: "move when both names are taken", method: "MOVE", src: "a.txt", dst: "x/b.txt",
			files: files{"a.txt": "a", "b.txt": "b", "x": "", "x/a.txt": "other"}, status: http.StatusCreated,
			want: files{"b.txt": "b", "x": "", "x/a.txt": "other", "x/b.txt": "a"},
		},
		{
			name: "move over a file", method: "MOVE", src: "a.txt", dst: "x/a.txt",
			files: files{"a.txt": "a", "x": "", "x/a.txt": "other"}, status: http.StatusNoContent,
			want: files{"x": "", "x/a.txt": "a"},
		},
		{
			name: "move without overwriting", method: "MOVE", src: "a.txt", dst: "b.txt", overwrite: "F",
			files: files{"a.txt": "a", "b.txt": "other"}, status: http.StatusPreconditionFailed,
			want: files{"a.txt": "a", "b.txt": "other"},
		},
		{
			name: "move over a file without the permission to remove it", method: "MOVE", src: "a.txt", dst: "b.txt",
			permission: allPermissions &^ (1 << common.PermRemove),
			files:      files{"a.txt": "a", "b.txt": "other"}, status: http.StatusForbidden,
			want: files{"a.txt": "a", "b.txt": "other"},
		},
		{
			name: "move a directory over another", method: "MOVE", src: "d", dst: "x/e",
			files: files{"d": "", "d/a.txt": "a", "x": "", "x/e": "", "x/e/b.txt": "other"}, status: http.StatusNoContent,
			want: files{"x": "", "x/e": "", "x/e/a.txt": "a"},
		},
		{
			name: "move over the directory of the source", method: "MOVE", src: "x/d/a.txt", dst: "x",
			files: files{"x": "", "x/d": "", "x/d/a.txt": "a"}, status: http.StatusForbidden,
			want: files{"x": "", "x/d": "", "x/d/a.txt": "a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for name, content := range tc.files {
				if content != "" {
					continue
				}
				if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for name, content := range tc.files {
				if content == "" {
					continue
				}
				if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			addition, err := json.Marshal(map[string]string{"root_folder_path": root})
			if err != nil {
				t.Fatal(err)
			}
			if tc.driver == "" {
				tc.driver = "Local"
			}
			id, err := op.CreateStorage(context.Background(), model.Storage{
				Driver: tc.driver, MountPath: "/test", Addition: string(addition),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := op.DeleteStorageById(context.Background(), id); err != nil {
					t.Error(err)
				}
			})
			if tc.permission == 0 {
				tc.permission = allPermissions
			}
			role := &model.Role{Name: tc.name, PermissionScopes: []model.PermissionEntry{{Path: "/", Permission: tc.permission}}}
			if err := db.CreateRole(role); err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(tc.method, "/dav/test/"+tc.src, nil)
			req.Header.Set("Destination", "/dav/test/"+tc.dst)
			if tc.overwrite != "" {
				req.Header.Set("Overwrite", tc.overwrite)
			}
			if tc.depth != "" {
				req.Header.Set("Depth", tc.depth)
			}
			user := &model.User{Role: model.Roles{int(role.ID)}, BasePath: "/"}
			req = req.WithContext(context.WithValue(req.Context(), "user", user))
			w := httptest.NewRecorder()
			(&Handler{Prefix: "/dav", LockSystem: NewMemLS()}).ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Errorf("status = %d, want %d: %s", w.Code, tc.status, w.Body)
			}

			got := files{}
			err = filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
				if err != nil || name == root {
					return err
				}
				var content []byte
				if !entry.IsDir() {
					if content, err = os.ReadFile(name); err != nil {
						return err
					}
				}
				name, err = filepath.Rel(root, name)
				got[filepath.ToSlash(name)] = string(content)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("files = %v, want %v", got, tc.want)
			}
		})
	}
}
