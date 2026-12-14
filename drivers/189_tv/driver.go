package _189_tv

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/go-resty/resty/v2"
)

type Cloud189TV struct {
	model.Storage
	Addition
	client *resty.Client

	sessionMu sync.Mutex
	session   *sessionInfo
	cancel    context.CancelFunc
	done      chan struct{}
}

func (d *Cloud189TV) Config() driver.Config {
	c := config
	c.NoOverwriteUpload = d.isFamily()
	return c
}

func (d *Cloud189TV) GetAddition() driver.Additional { return &d.Addition }

func (d *Cloud189TV) isFamily() bool { return d.Type == "family" }

func (d *Cloud189TV) Init(ctx context.Context) error {
	if err := d.Drop(ctx); err != nil {
		return err
	}
	d.client = base.RestyClient
	if d.OrderBy == "" {
		d.OrderBy = "filename"
	}
	if d.isFamily() {
		if d.RootFolderID == "-11" {
			d.RootFolderID = ""
		}
	} else if d.RootFolderID == "" {
		d.RootFolderID = "-11"
	}
	if err := d.login(ctx); err != nil {
		return err
	}
	if d.isFamily() && d.FamilyID == "" {
		var resp struct {
			Families []struct {
				ID int64 `json:"familyId"`
			} `json:"familyInfoResp"`
		}
		if _, err := d.request(ctx, apiURL+"/family/manage/getFamilyList.action", http.MethodGet, nil, &resp, true); err != nil {
			return err
		}
		if len(resp.Families) == 0 {
			return fmt.Errorf("no family cloud found; please fill in family_id")
		}
		d.FamilyID = fmt.Sprint(resp.Families[0].ID)
		op.MustSaveDriverStorage(d)
	}
	// Storage initialization contexts may end as soon as the admin request ends.
	keepCtx, cancel := context.WithCancel(context.Background())
	d.cancel, d.done = cancel, make(chan struct{})
	go func() {
		defer close(d.done)
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-keepCtx.Done():
				return
			case <-ticker.C:
				if _, err := d.request(keepCtx, apiURL+"/keepUserSession.action", http.MethodGet, nil, nil, false); err != nil && keepCtx.Err() == nil {
					utils.Log.Warnf("189 TV: failed to keep session alive: %v", err)
				}
			}
		}
	}()
	return nil
}

func (d *Cloud189TV) Drop(ctx context.Context) error {
	if d.cancel != nil {
		d.cancel()
		<-d.done
		d.cancel, d.done = nil, nil
	}
	return nil
}

var _ driver.Driver = (*Cloud189TV)(nil)
