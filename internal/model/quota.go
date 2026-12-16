package model

import "errors"

// StorageQuota describes account quota, not the sum of files in a directory.
type StorageQuota struct {
	Total int64
	Used  int64
}

func (q StorageQuota) Validate() error {
	if q.Total < 0 || q.Used < 0 {
		return errors.New("invalid storage quota")
	}
	return nil
}

func (q StorageQuota) Available() int64 {
	if q.Used >= q.Total {
		return 0
	}
	return q.Total - q.Used
}
