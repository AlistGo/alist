package _189_tv

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/go-resty/resty/v2"
)

func (y *Cloud189TV) fileURL(action string) string {
	prefix := apiURL
	if y.isFamily() {
		prefix += "/family/file"
	}
	return prefix + "/" + action + ".action"
}

func (y *Cloud189TV) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	const pageSize = 130
	objects := make([]model.Obj, 0, pageSize)
	for page := 1; ; page++ {
		var result Cloud189FilesResp
		_, err := y.request(ctx, y.fileURL("listFiles"), http.MethodGet, func(r *resty.Request) {
			orderBy := y.OrderBy
			if orderBy == "" {
				orderBy = "filename"
			}
			if y.isFamily() {
				orderBy = map[string]string{"filename": "1", "filesize": "2", "lastOpTime": "3"}[orderBy]
				r.SetQueryParam("familyId", y.FamilyID)
			} else {
				r.SetQueryParam("recursive", "0")
			}
			r.SetQueryParams(map[string]string{
				"folderId": dir.GetID(), "fileType": "0", "mediaAttr": "0", "iconOption": "5",
				"pageNum": strconv.Itoa(page), "pageSize": strconv.Itoa(pageSize),
				"orderBy": orderBy, "descending": strconv.FormatBool(y.OrderDirection == "desc"),
			})
		}, &result, y.isFamily())
		if err != nil {
			return nil, err
		}
		if result.FileListAO == nil {
			return nil, fmt.Errorf("189 TV response is missing the file list")
		}
		for i := range result.FileListAO.FolderList {
			objects = append(objects, &result.FileListAO.FolderList[i])
		}
		for i := range result.FileListAO.FileList {
			objects = append(objects, &result.FileListAO.FileList[i])
		}
		if len(result.FileListAO.FolderList)+len(result.FileListAO.FileList) < pageSize {
			return objects, nil
		}
	}
}

func (y *Cloud189TV) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	var result struct {
		URL string `json:"fileDownloadUrl"`
	}
	_, err := y.request(ctx, y.fileURL("getFileDownloadUrl"), http.MethodGet, func(r *resty.Request) {
		r.SetQueryParam("fileId", file.GetID())
		if y.isFamily() {
			r.SetQueryParam("familyId", y.FamilyID)
		} else {
			r.SetQueryParams(map[string]string{"dt": "3", "flag": "1"})
		}
	}, &result, y.isFamily())
	if err != nil {
		return nil, err
	}
	if result.URL == "" {
		return nil, fmt.Errorf("download URL is empty")
	}
	result.URL = strings.Replace(html.UnescapeString(result.URL), "http://", "https://", 1)
	// Keep the configured transport, while allowing the caller to fetch the final URL.
	client := *y.client.GetClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, result.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", base.UserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, transportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		location, err := resp.Location()
		if err != nil {
			return nil, err
		}
		result.URL = location.String()
	} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("download request failed: HTTP %d", resp.StatusCode)
	}
	return &model.Link{URL: result.URL, Header: http.Header{"User-Agent": {base.UserAgent}}}, nil
}

func (y *Cloud189TV) MakeDir(ctx context.Context, parent model.Obj, name string) (model.Obj, error) {
	var result Cloud189Folder
	_, err := y.request(ctx, y.fileURL("createFolder"), http.MethodPost, func(r *resty.Request) {
		r.SetQueryParams(map[string]string{"folderName": name, "relativePath": ""})
		if y.isFamily() {
			r.SetQueryParams(map[string]string{"familyId": y.FamilyID, "parentId": parent.GetID()})
		} else {
			r.SetQueryParam("parentFolderId", parent.GetID())
		}
	}, &result, y.isFamily())
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func (y *Cloud189TV) Rename(ctx context.Context, source model.Obj, name string) (model.Obj, error) {
	params := make(map[string]string)
	method := http.MethodPost
	if y.isFamily() {
		method = http.MethodGet
		params["familyId"] = y.FamilyID
	}
	var result model.Obj
	action := "renameFile"
	if source.IsDir() {
		action = "renameFolder"
		params["folderId"], params["destFolderName"] = source.GetID(), name
		result = &Cloud189Folder{}
	} else {
		params["fileId"], params["destFileName"] = source.GetID(), name
		file := &Cloud189File{}
		if original, ok := source.(*Cloud189File); ok {
			file.Icon = original.Icon
		}
		result = file
	}
	_, err := y.request(ctx, y.fileURL(action), method, func(r *resty.Request) { r.SetQueryParams(params) }, result, y.isFamily())
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (y *Cloud189TV) Move(ctx context.Context, source, target model.Obj) (model.Obj, error) {
	if err := y.batchTask(ctx, "MOVE", source, target, 400*time.Millisecond); err != nil {
		return nil, err
	}
	return source, nil
}

func (y *Cloud189TV) Copy(ctx context.Context, source, target model.Obj) error {
	return y.batchTask(ctx, "COPY", source, target, time.Second)
}

func (y *Cloud189TV) Remove(ctx context.Context, source model.Obj) error {
	return y.batchTask(ctx, "DELETE", source, nil, 200*time.Millisecond)
}

func (y *Cloud189TV) batchTask(ctx context.Context, kind string, source, target model.Obj, interval time.Duration) error {
	folder := 0
	if source.IsDir() {
		folder = 1
	}
	infos, err := json.Marshal([]BatchTaskInfo{{FileId: source.GetID(), FileName: source.GetName(), IsFolder: folder}})
	if err != nil {
		return err
	}
	var task CreateBatchTaskResp
	_, err = y.request(ctx, apiURL+"/batch/createBatchTask.action", http.MethodPost, func(r *resty.Request) {
		params := map[string]string{"type": kind, "taskInfos": string(infos)}
		if target != nil {
			params["targetFolderId"], params["targetFileName"] = target.GetID(), target.GetName()
		}
		if y.isFamily() {
			params["familyId"] = y.FamilyID
		}
		r.SetFormData(params)
	}, &task, y.isFamily())
	if err != nil {
		return err
	}
	if task.TaskID == "" {
		return fmt.Errorf("batch task ID is empty")
	}
	for {
		var state BatchTaskStateResp
		_, err := y.request(ctx, apiURL+"/batch/checkBatchTask.action", http.MethodPost, func(r *resty.Request) {
			r.SetFormData(map[string]string{"type": kind, "taskId": task.TaskID})
		}, &state, false)
		if err != nil {
			return err
		}
		switch state.TaskStatus {
		case 1, 3:
		case 2:
			return fmt.Errorf("batch task conflicts with the destination")
		case 4:
			if state.FailedCount != 0 || state.SkipCount != 0 || state.SuccessedCount < state.SubTaskCount {
				return fmt.Errorf("batch task incomplete: succeeded=%d failed=%d skipped=%d total=%d", state.SuccessedCount, state.FailedCount, state.SkipCount, state.SubTaskCount)
			}
			return nil
		default:
			return fmt.Errorf("unexpected batch task status: %d", state.TaskStatus)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
