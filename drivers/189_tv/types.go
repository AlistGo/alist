package _189_tv

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/pkg/utils"
)

// Time accepts the date formats returned by the personal and family APIs.
type Time time.Time

func (t *Time) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	return t.parse(s)
}

func (t *Time) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var s string
	if err := d.DecodeElement(&s, &start); err != nil {
		return err
	}
	return t.parse(s)
}

func (t *Time) parse(s string) error {
	s = strings.NewReplacer("\u202f", " ", "\u00a0", " ").Replace(s)
	var err error
	for _, candidate := range []string{s, s + " +08"} {
		for _, layout := range []string{"2006-01-02 15:04:05 -07", "Jan 2, 2006 3:04:05 PM -07", "Jan 2, 2006, 3:04:05 PM -07"} {
			var v time.Time
			v, err = time.Parse(layout, candidate)
			if err == nil {
				*t = Time(v)
				return nil
			}
		}
	}
	return err
}

// String preserves numeric file IDs without floating point conversion.
type String string

func (s *String) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var value string
		if err := json.Unmarshal(b, &value); err != nil {
			return err
		}
		*s = String(value)
		return nil
	}
	var number json.Number
	if err := json.Unmarshal(b, &number); err != nil {
		return err
	}
	if bytes.Equal(b, []byte("null")) {
		return fmt.Errorf("file ID is null")
	}
	*s = String(number.String())
	return nil
}

func (s *String) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var value string
	if err := d.DecodeElement(&value, &start); err != nil {
		return err
	}
	*s = String(value)
	return nil
}

type Cloud189File struct {
	ID         String `json:"id"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	Md5        string `json:"md5"`
	LastOpTime Time   `json:"lastOpTime"`
	CreateDate Time   `json:"createDate"`
	Icon       struct {
		SmallUrl string `json:"smallUrl"`
	} `json:"icon"`
}

func (f *Cloud189File) GetSize() int64          { return f.Size }
func (f *Cloud189File) GetName() string         { return f.Name }
func (f *Cloud189File) ModTime() time.Time      { return time.Time(f.LastOpTime) }
func (f *Cloud189File) CreateTime() time.Time   { return time.Time(f.CreateDate) }
func (f *Cloud189File) IsDir() bool             { return false }
func (f *Cloud189File) GetID() string           { return string(f.ID) }
func (f *Cloud189File) GetPath() string         { return "" }
func (f *Cloud189File) Thumb() string           { return f.Icon.SmallUrl }
func (f *Cloud189File) GetHash() utils.HashInfo { return utils.NewHashInfo(utils.MD5, f.Md5) }

type Cloud189Folder struct {
	ID         String `json:"id"`
	Name       string `json:"name"`
	LastOpTime Time   `json:"lastOpTime"`
	CreateDate Time   `json:"createDate"`
}

func (f *Cloud189Folder) GetSize() int64          { return 0 }
func (f *Cloud189Folder) GetName() string         { return f.Name }
func (f *Cloud189Folder) ModTime() time.Time      { return time.Time(f.LastOpTime) }
func (f *Cloud189Folder) CreateTime() time.Time   { return time.Time(f.CreateDate) }
func (f *Cloud189Folder) IsDir() bool             { return true }
func (f *Cloud189Folder) GetID() string           { return string(f.ID) }
func (f *Cloud189Folder) GetPath() string         { return "" }
func (f *Cloud189Folder) GetHash() utils.HashInfo { return utils.HashInfo{} }

type Cloud189FilesResp struct {
	FileListAO *struct {
		FileList   []Cloud189File   `json:"fileList"`
		FolderList []Cloud189Folder `json:"folderList"`
	} `json:"fileListAO"`
}

type BatchTaskInfo struct {
	FileId   string `json:"fileId"`
	FileName string `json:"fileName"`
	IsFolder int    `json:"isFolder"`
}

type CreateBatchTaskResp struct {
	TaskID string `json:"taskId"`
}

type BatchTaskStateResp struct {
	FailedCount    int `json:"failedCount"`
	SkipCount      int `json:"skipCount"`
	SubTaskCount   int `json:"subTaskCount"`
	SuccessedCount int `json:"successedCount"`
	TaskStatus     int `json:"taskStatus"`
}

type CreateUploadFileResp struct {
	UploadFileId   int64  `json:"uploadFileId"`
	FileUploadUrl  string `json:"fileUploadUrl"`
	FileCommitUrl  string `json:"fileCommitUrl"`
	FileDataExists int    `json:"fileDataExists"`
}

type GetUploadFileStatusResp struct {
	CreateUploadFileResp
	DataSize int64 `json:"dataSize"`
	Size     int64 `json:"size"`
}

func (r *GetUploadFileStatusResp) GetSize() int64 { return r.DataSize + r.Size }

type OldCommitUploadFileResp struct {
	XMLName    xml.Name `xml:"file"`
	ID         String   `xml:"id"`
	Name       string   `xml:"name"`
	Size       int64    `xml:"size"`
	Md5        string   `xml:"md5"`
	CreateDate Time     `xml:"createDate"`
}

func (f *OldCommitUploadFileResp) toFile() *Cloud189File {
	return &Cloud189File{ID: f.ID, Name: f.Name, Size: f.Size, Md5: f.Md5, CreateDate: f.CreateDate, LastOpTime: f.CreateDate}
}
