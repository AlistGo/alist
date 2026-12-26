package webdav

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/pkg/gowebdav"
	"github.com/alist-org/alist/v3/pkg/utils"
)

type TinkCloud struct {
	WebDav
	account struct {
		driver.RootPath
		Username string `json:"username" required:"true" help:"TinkCloud account email (including accounts linked to TinkMail)"`
		Password string `json:"password" required:"true" help:"Create a client token at https://tinkcloud.com/settings/tokens"`
	}
}

func init() {
	op.RegisterDriver(func() driver.Driver { return &TinkCloud{} })
}

func (d *TinkCloud) Config() driver.Config {
	c := config
	c.Name = "TinkCloud (TinkMail)"
	c.CheckStatus = true
	return c
}

func (d *TinkCloud) GetAddition() driver.Additional { return &d.account }

func (d *TinkCloud) Init(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	user := strings.TrimSpace(d.account.Username)
	token := strings.TrimSpace(d.account.Password)
	addr, err := mail.ParseAddress(user)
	if err != nil || addr.Address != user || strings.Contains(user, ":") {
		return errors.New("TinkCloud requires the full account email, including @ and the domain (e.g. name@tinkmail.me)")
	}
	if token == "" {
		return errors.New("create a TinkCloud client token at https://tinkcloud.com/settings/tokens")
	}
	d.account.RootFolderPath = utils.FixAndCleanPath(d.account.RootFolderPath)
	c := gowebdav.NewClient("https://tinkcloud.com/dav/", user, token)
	// Stat negotiates Basic auth before Link or a non-replayable upload.
	c.SetTimeout(30 * time.Second)
	root, err := c.Stat(gowebdav.FixSlash(d.account.RootFolderPath))
	if gowebdav.IsErrCode(err, http.StatusUnauthorized) {
		return errors.New("TinkCloud rejected the email or client token (401). Use the TinkCloud account email and a token from https://tinkcloud.com/settings/tokens")
	}
	if err != nil {
		return fmt.Errorf("TinkCloud: cannot open root directory: %w", err)
	}
	if root == nil || !root.IsDir() {
		return errors.New("TinkCloud root must be a directory")
	}
	c.SetTimeout(0)
	d.WebDav.RootPath = d.account.RootPath
	d.client = c
	return nil
}
