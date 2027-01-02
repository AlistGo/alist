// Copyright 2014 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package webdav

import (
	"context"
	"errors"
	"net/http"
	"path"
	"path/filepath"
	"strings"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/fs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/stream"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/alist-org/alist/v3/pkg/utils/random"
	"github.com/alist-org/alist/v3/server/common"
)

// slashClean is equivalent to but slightly more efficient than
// path.Clean("/" + name).
func slashClean(name string) string {
	if name == "" || name[0] != '/' {
		name = "/" + name
	}
	return path.Clean(name)
}

// exists reports whether there is a file or directory at name.
func exists(ctx context.Context, name string) (bool, error) {
	_, err := fs.Get(ctx, name, &fs.GetArgs{NoLog: true})
	if errs.IsNotFoundError(err) {
		return false, nil
	}
	return err == nil, err
}

// prepareDestination checks that src can be copied or moved to dst, and removes
// what is at dst if it may be overwritten. Without an error, the status is the
// one to send when the copy or move is done.
func prepareDestination(ctx context.Context, src, dst string, overwrite bool) (status int, err error) {
	if utils.IsSubPath(src, dst) {
		return http.StatusForbidden, errSourceOverlap
	}
	if ok, err := exists(ctx, src); err != nil {
		return http.StatusInternalServerError, err
	} else if !ok {
		return http.StatusNotFound, errs.ObjectNotFound
	}
	// Section 9.8.5 says that "The server MUST NOT create those intermediate
	// collections automatically."
	if ok, err := exists(ctx, path.Dir(dst)); err != nil {
		return http.StatusInternalServerError, err
	} else if !ok {
		return http.StatusConflict, errs.ObjectNotFound
	}
	if ok, err := exists(ctx, dst); err != nil {
		return http.StatusInternalServerError, err
	} else if !ok {
		return http.StatusCreated, nil
	}
	if !overwrite {
		return http.StatusPreconditionFailed, errDestinationExists
	}
	// src must not be removed together with dst. Some storages ignore the case.
	lowSrc, lowDst := strings.ToLower(src), strings.ToLower(dst)
	if utils.IsSubPath(lowDst, lowSrc) || utils.IsSubPath(lowSrc, lowDst) {
		return http.StatusForbidden, errSourceOverlap
	}
	// Section 10.6 says that "If a COPY or MOVE is performed, the server MUST
	// perform a DELETE with "Depth: infinity" on the destination resource."
	user := ctx.Value("user").(*model.User)
	if !common.HasPermission(common.MergeRolePermissions(user, dst), common.PermRemove) {
		return http.StatusForbidden, errs.PermissionDenied
	}
	if err := fs.Remove(ctx, dst); err != nil {
		return http.StatusInternalServerError, err
	}
	return http.StatusNoContent, nil
}

// moveFiles moves files and/or directories from src to dst.
//
// See section 9.9.4 for when various HTTP status codes apply.
func moveFiles(ctx context.Context, src, dst string, overwrite bool) (status int, err error) {
	srcDir := path.Dir(src)
	dstDir := path.Dir(dst)
	srcName := path.Base(src)
	dstName := path.Base(dst)
	user := ctx.Value("user").(*model.User)
	perm := common.MergeRolePermissions(user, src)
	if srcDir != dstDir && !common.HasPermission(perm, common.PermMove) {
		return http.StatusForbidden, nil
	}
	if srcName != dstName && !common.HasPermission(perm, common.PermRename) {
		return http.StatusForbidden, nil
	}
	if srcDir != dstDir {
		// fs.Move refuses these too, but then dst would be removed already.
		if !common.IsPathInRoleScope(user, dstDir) {
			return http.StatusForbidden, errs.PermissionDenied
		}
		if err = checkSameStorage(src, dstDir); err != nil {
			return http.StatusInternalServerError, err
		}
	}
	status = http.StatusCreated
	// If only the case of the name changes, a storage that ignores the case finds
	// src at dst.
	if srcDir != dstDir || !strings.EqualFold(srcName, dstName) {
		status, err = prepareDestination(ctx, src, dst, overwrite)
		if err != nil {
			return status, err
		}
	}
	if srcDir == dstDir {
		err = fs.Rename(ctx, src, dstName)
	} else {
		err = moveToDir(ctx, src, dst)
	}
	if err != nil {
		return http.StatusInternalServerError, err
	}
	return status, nil
}

func checkSameStorage(src, dst string) error {
	srcStorage, err := fs.GetStorage(src, &fs.GetStoragesArgs{})
	if err != nil {
		return err
	}
	dstStorage, err := fs.GetStorage(dst, &fs.GetStoragesArgs{})
	if err != nil {
		return err
	}
	if srcStorage.GetStorage() != dstStorage.GetStorage() {
		return errs.MoveBetweenTwoStorages
	}
	return nil
}

// moveToDir moves src to dst, which is in another directory. Storages keep the
// name when they move a file, so it has to be renamed before or after that. It
// is renamed before if another file in the directory of dst has the old name.
func moveToDir(ctx context.Context, src, dst string) error {
	srcDir, srcName := path.Dir(src), path.Base(src)
	dstDir, dstName := path.Dir(dst), path.Base(dst)
	name := srcName
	if srcName != dstName {
		taken, err := exists(ctx, path.Join(dstDir, srcName))
		if err != nil {
			return err
		}
		if taken {
			name = dstName
			if taken, err = exists(ctx, path.Join(srcDir, dstName)); err != nil {
				return err
			} else if taken {
				name = random.String(8) + "-" + dstName
			}
			if err = fs.Rename(ctx, src, name); err != nil {
				return err
			}
		}
	}
	if err := fs.Move(ctx, path.Join(srcDir, name), dstDir); err != nil {
		if name != srcName {
			_ = fs.Rename(ctx, path.Join(srcDir, name), srcName)
		}
		return err
	}
	if name == dstName {
		return nil
	}
	return fs.Rename(ctx, path.Join(dstDir, name), dstName)
}

// copyFiles copies files and/or directories from src to dst.
//
// See section 9.8.5 for when various HTTP status codes apply.
func copyFiles(ctx context.Context, src, dst string, overwrite bool, depth int) (status int, err error) {
	dstDir := path.Dir(dst)
	user := ctx.Value("user").(*model.User)
	if !common.IsPathInRoleScope(user, dstDir) {
		return http.StatusForbidden, errs.PermissionDenied
	}
	status, err = prepareDestination(ctx, src, dst, overwrite)
	if err != nil {
		return status, err
	}
	srcObj, err := fs.Get(ctx, src, &fs.GetArgs{})
	if err != nil {
		return http.StatusInternalServerError, err
	}
	switch {
	case srcObj.IsDir() && depth == 0:
		err = fs.MakeDir(ctx, dst)
	case path.Base(src) == path.Base(dst):
		_, err = fs.Copy(context.WithValue(ctx, conf.NoTaskKey, struct{}{}), src, dstDir)
	case srcObj.IsDir():
		err = copyDirAs(ctx, src, dst)
	default:
		err = copyFileAs(ctx, src, dst)
	}
	if err != nil {
		return http.StatusInternalServerError, err
	}
	return status, nil
}

// copyDirAs copies the directory src to dst, which has another name. Storages
// keep the name when they copy a directory, so its content is copied instead.
func copyDirAs(ctx context.Context, src, dst string) error {
	storage, actualPath, err := op.GetStorageAndActualPath(src)
	if err != nil {
		return err
	}
	objs, err := op.List(ctx, storage, actualPath, model.ListArgs{ReqPath: src})
	if err != nil {
		return err
	}
	if err = fs.MakeDir(ctx, dst); err != nil {
		return err
	}
	for _, obj := range objs {
		if _, err = fs.Copy(ctx, path.Join(src, obj.GetName()), dst); err != nil {
			return err
		}
	}
	return nil
}

// copyFileAs copies the file src to dst, which has another name. Storages keep
// the name when they copy a file, so the copy is renamed after that. The file is
// uploaded if the storage can't copy it or if another file in the directory of
// dst has the old name.
func copyFileAs(ctx context.Context, src, dst string) error {
	dstDir, dstName := path.Dir(dst), path.Base(dst)
	srcStorage, srcActualPath, err := op.GetStorageAndActualPath(src)
	if err != nil {
		return err
	}
	dstStorage, dstDirActualPath, err := op.GetStorageAndActualPath(dstDir)
	if err != nil {
		return err
	}
	if srcStorage.GetStorage() == dstStorage.GetStorage() {
		copied := path.Join(dstDir, path.Base(src))
		taken, err := exists(ctx, copied)
		if err != nil {
			return err
		}
		if !taken {
			err = op.Copy(ctx, srcStorage, srcActualPath, dstDirActualPath)
			if err == nil {
				if err = fs.Rename(ctx, copied, dstName); err != nil {
					_ = fs.Remove(ctx, copied)
				}
				return err
			}
			if !errors.Is(err, errs.NotImplement) && !errors.Is(err, errs.NotSupport) {
				return err
			}
		}
	}
	link, obj, err := op.Link(ctx, srcStorage, srcActualPath, model.LinkArgs{Header: http.Header{}})
	if err != nil {
		return err
	}
	file, err := stream.NewSeekableStream(stream.FileStream{
		Obj: &model.ObjWrapName{Name: dstName, Obj: obj},
		Ctx: ctx,
	}, link)
	if err != nil {
		return err
	}
	defer file.Close()
	return fs.PutDirectly(ctx, dstDir, file)
}

// walkFS traverses filesystem fs starting at name up to depth levels.
//
// Allowed values for depth are 0, 1 or infiniteDepth. For each visited node,
// walkFS calls walkFn. If a visited file system node is a directory and
// walkFn returns path.SkipDir, walkFS will skip traversal of this node.
func walkFS(ctx context.Context, depth int, name string, info model.Obj, walkFn func(reqPath string, info model.Obj, err error) error) error {
	// This implementation is based on Walk's code in the standard path/path package.
	err := walkFn(name, info, nil)
	if err != nil {
		if info.IsDir() && err == filepath.SkipDir {
			return nil
		}
		return err
	}
	if !info.IsDir() || depth == 0 {
		return nil
	}
	if depth == 1 {
		depth = 0
	}
	meta, _ := op.GetNearestMeta(name)
	user := ctx.Value("user").(*model.User)
	// Read directory names.
	objs, err := fs.List(context.WithValue(ctx, "meta", meta), name, &fs.ListArgs{})
	//f, err := fs.OpenFile(ctx, name, os.O_RDONLY, 0)
	//if err != nil {
	//	return walkFn(name, info, err)
	//}
	//fileInfos, err := f.Readdir(0)
	//f.Close()
	if err != nil {
		return walkFn(name, info, err)
	}

	for _, fileInfo := range objs {
		filename := path.Join(name, fileInfo.GetName())
		if !common.CanReadPathByRole(user, filename) {
			continue
		}
		if err != nil {
			if err := walkFn(filename, fileInfo, err); err != nil && err != filepath.SkipDir {
				return err
			}
		} else {
			err = walkFS(ctx, depth, filename, fileInfo, walkFn)
			if err != nil {
				if !fileInfo.IsDir() || err != filepath.SkipDir {
					return err
				}
			}
		}
	}
	return nil
}
