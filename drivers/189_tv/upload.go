package _189_tv

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/go-resty/resty/v2"
)

func (y *Cloud189TV) Put(ctx context.Context, dst model.Obj, file model.FileStreamer, up driver.UpdateProgress) (model.Obj, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if file.GetSize() < 0 {
		return nil, fmt.Errorf("upload size must be known")
	}
	var uploadInfo *CreateUploadFileResp
	knownMD5 := file.GetHash().GetHash(utils.MD5)
	if y.RapidUpload && !file.IsForceStreamUpload() && len(knownMD5) == utils.MD5.Width {
		var err error
		uploadInfo, err = y.createUpload(ctx, dst.GetID(), knownMD5, file.GetName(), file.GetSize())
		if err != nil {
			return nil, err
		}
		if uploadInfo.FileDataExists == 1 {
			obj, err := y.commitUpload(ctx, uploadInfo)
			if err == nil && up != nil {
				up(100)
			}
			return obj, err
		}
	}
	hash := utils.MD5.NewFunc()
	cache := file.GetFile()
	if cache != nil {
		if _, err := cache.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		if err := utils.CopyWithCtx(ctx, hash, cache, 0, nil); err != nil {
			return nil, err
		}
	} else {
		temp, err := os.CreateTemp(conf.Conf.TempDir, "file-*")
		if err != nil {
			return nil, err
		}
		err = utils.CopyWithCtx(ctx, io.MultiWriter(temp, hash), file, 0, nil)
		if err == nil {
			var stat os.FileInfo
			stat, err = temp.Stat()
			if err == nil && stat.Size() != file.GetSize() {
				err = fmt.Errorf("upload source size is %d, expected %d", stat.Size(), file.GetSize())
			}
		}
		if err != nil {
			_ = temp.Close()
			_ = os.Remove(temp.Name())
			return nil, err
		}
		file.SetTmpFile(temp)
		cache = temp
	}
	if _, err := cache.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	md5 := hex.EncodeToString(hash.Sum(nil))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if uploadInfo == nil || knownMD5 != md5 {
		var err error
		uploadInfo, err = y.createUpload(ctx, dst.GetID(), md5, file.GetName(), file.GetSize())
		if err != nil {
			return nil, err
		}
	}
	status := GetUploadFileStatusResp{CreateUploadFileResp: *uploadInfo}
	for status.GetSize() < file.GetSize() && status.FileDataExists != 1 {
		offset := status.GetSize()
		if offset < 0 {
			return nil, fmt.Errorf("invalid upload offset: %d", offset)
		}
		if _, err := cache.Seek(offset, io.SeekStart); err != nil {
			return nil, err
		}
		headers := map[string]string{
			"ResumePolicy": "1", "Expect": "100-continue",
			"Content-Length": strconv.FormatInt(file.GetSize()-offset, 10),
		}
		if y.isFamily() {
			headers["FamilyId"], headers["UploadFileId"] = y.FamilyID, strconv.FormatInt(status.UploadFileId, 10)
		} else {
			headers["Edrive-UploadFileId"] = strconv.FormatInt(status.UploadFileId, 10)
		}
		reader := driver.NewLimitedUploadStream(ctx, io.NopCloser(cache))
		_, uploadErr := y.upload(ctx, status.FileUploadUrl, headers, io.LimitReader(reader, file.GetSize()-offset))
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var apiErr *RespErr
		if errors.As(uploadErr, &apiErr) && apiErr.Code != "InputStreamReadError" {
			return nil, uploadErr
		}
		statusURL := apiURL + "/getUploadFileStatus.action"
		if y.isFamily() {
			statusURL = apiURL + "/family/file/getFamilyFileStatus.action"
		}
		_, err := y.request(ctx, statusURL, http.MethodGet, func(r *resty.Request) {
			r.SetQueryParams(map[string]string{"uploadFileId": strconv.FormatInt(status.UploadFileId, 10), "resumePolicy": "1"})
			if y.isFamily() {
				r.SetQueryParam("familyId", y.FamilyID)
			}
		}, &status, y.isFamily())
		if err != nil {
			return nil, err
		}
		if status.GetSize() > file.GetSize() || (status.FileDataExists != 1 && status.GetSize() <= offset) {
			err := fmt.Errorf("upload did not advance to a valid offset: previous=%d current=%d total=%d", offset, status.GetSize(), file.GetSize())
			if uploadErr != nil {
				return nil, fmt.Errorf("%w: %v", err, uploadErr)
			}
			return nil, err
		}
		if up != nil {
			up(float64(status.GetSize()) / float64(file.GetSize()) * 100)
		}
	}
	obj, err := y.commitUpload(ctx, &status.CreateUploadFileResp)
	if err == nil && up != nil {
		up(100)
	}
	return obj, err
}

func (y *Cloud189TV) createUpload(ctx context.Context, parentID, md5, name string, size int64) (*CreateUploadFileResp, error) {
	var result CreateUploadFileResp
	fullURL := apiURL + "/createUploadFile.action"
	if y.isFamily() {
		fullURL = apiURL + "/family/file/createFamilyFile.action"
	}
	_, err := y.request(ctx, fullURL, http.MethodPost, func(r *resty.Request) {
		if y.isFamily() {
			r.SetQueryParams(map[string]string{
				"familyId": y.FamilyID, "parentId": parentID, "fileMd5": md5,
				"fileName": name, "fileSize": strconv.FormatInt(size, 10), "resumePolicy": "1",
			})
		} else {
			r.SetFormData(map[string]string{
				"parentFolderId": parentID, "fileName": name, "size": strconv.FormatInt(size, 10), "md5": md5,
				"opertype": "3", "flag": "1", "resumePolicy": "1", "isLog": "0",
			})
		}
	}, &result, y.isFamily())
	if err != nil {
		return nil, err
	}
	if result.UploadFileId == 0 || result.FileCommitUrl == "" || (result.FileDataExists != 1 && size > 0 && result.FileUploadUrl == "") {
		return nil, fmt.Errorf("upload session is incomplete")
	}
	return &result, nil
}

func (y *Cloud189TV) commitUpload(ctx context.Context, info *CreateUploadFileResp) (model.Obj, error) {
	var result OldCommitUploadFileResp
	_, err := y.request(ctx, info.FileCommitUrl, http.MethodPost, func(r *resty.Request) {
		if y.isFamily() {
			r.SetHeaders(map[string]string{
				"ResumePolicy": "1", "UploadFileId": strconv.FormatInt(info.UploadFileId, 10), "FamilyId": y.FamilyID,
			})
		} else {
			r.SetFormData(map[string]string{
				"opertype": "3", "resumePolicy": "1", "uploadFileId": strconv.FormatInt(info.UploadFileId, 10), "isLog": "0",
			})
		}
	}, &result, y.isFamily())
	if err != nil {
		return nil, err
	}
	if result.ID == "" {
		return nil, fmt.Errorf("upload commit returned no file ID")
	}
	return result.toFile(), nil
}

// Upload bodies are resumed using the server offset; they must not be replayed by
// the JSON/XML request helper when a session or connection expires.
func (y *Cloud189TV) upload(ctx context.Context, fullURL string, headers map[string]string, reader io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, fullURL, reader)
	if err != nil {
		return nil, err
	}
	query := req.URL.Query()
	for key, value := range clientSuffix() {
		query.Set(key, value)
	}
	req.URL.RawQuery = query.Encode()
	req.Header.Set("User-Agent", userAgent)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	req.ContentLength, err = strconv.ParseInt(headers["Content-Length"], 10, 64)
	if err != nil {
		return nil, err
	}
	signature, err := y.signatureHeaders(ctx, fullURL, http.MethodPut, y.isFamily())
	if err != nil {
		return nil, err
	}
	for key, value := range signature {
		req.Header.Set(key, value)
	}
	resp, err := y.client.GetClient().Do(req)
	if err != nil {
		return nil, transportError(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(body))) == 0 && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return body, nil
	}
	return body, decodeResponse(body, resp.StatusCode, nil)
}
