package mcp

import (
	"context"
	"crypto/rand"
	"errors"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/mark3labs/mcp-go/mcp"
	sdk "github.com/mark3labs/mcp-go/server"
	log "github.com/sirupsen/logrus"
)

type Plan struct {
	Operation  string     `json:"operation,omitempty"`
	ID         string     `json:"task_id"`
	KeyID      uint       `json:"key_id"`
	State      string     `json:"state"`
	Expires    time.Time  `json:"expires_at"`
	Created    time.Time  `json:"created_at"`
	Items      []PlanItem `json:"items"`
	Bytes      int64      `json:"total_bytes"`
	Relay      bool       `json:"server_relay"`
	Text       string     `json:"text,omitempty"`
	owner      uint
	policyJSON string
	revision   uint
}

var reviewWorkers = make(chan struct{}, 4)

func (p Plan) snapshot() Plan {
	p.Items = slices.Clone(p.Items)
	return p
}

func (p Plan) authorize(ctx context.Context) (context.Context, *model.User, bool) {
	key, err := db.ActiveScopedKey(p.owner, p.KeyID)
	if err != nil || key.Revision != p.revision || key.PolicyJSON != p.policyJSON {
		return ctx, nil, false
	}
	u, err := db.GetUserById(p.owner)
	if err != nil || u.Disabled || u.IsGuest() || loadRoles(u) != nil {
		return ctx, nil, false
	}
	policy, _ := effective(ctx, u, key)
	if policy == nil || len(policy.Roots) == 0 {
		return ctx, nil, false
	}
	switch {
	case p.Operation == "" && policy.RequestWrite:
	case p.Operation == "mkdir" && policy.RequestMkdir:
	case isOrganization(p.Operation) && policy.RequestOrganize:
	default:
		return ctx, nil, false
	}
	ctx = context.WithValue(ctx, "user", u)
	return context.WithValue(ctx, policyKey, policy), u, true
}

// The web decision only identifies the immutable preview. An atomic database
// transition wins the race between approvals, rejection and expiration.
func DecidePlan(ctx context.Context, owner, key uint, id string, approve bool, operation ...string) (Plan, bool) {
	p, ok := getPlan(owner, key, id)
	if !ok || p.State != "pending" {
		return Plan{}, false
	}
	if !approve {
		p.State = "rejected"
		p.Text = ""
		return p, advancePlan(p, "pending") == nil
	}
	// A client that rendered a legacy draft must never approve a relocation.
	if p.Operation != "" && (len(operation) != 1 || operation[0] != p.Operation) {
		return Plan{}, false
	}
	if _, _, ok = p.authorize(ctx); !ok {
		return Plan{}, false
	}
	select {
	case reviewWorkers <- struct{}{}:
	default:
		return Plan{}, false
	}
	p.State = "queued"
	if advancePlan(p, "pending") != nil {
		<-reviewWorkers
		return Plan{}, false
	}
	go runPlan(p.snapshot())
	p.Text = ""
	return p, true
}

func runPlan(p Plan) {
	previous := "queued"
	defer func() {
		defer func() { <-reviewWorkers }()
		if recover() != nil {
			p.State = "interrupted"
			log.Warn("MCP task interrupted during execution")
		}
		p.Text = ""
		if err := advancePlan(p, previous); err != nil {
			log.Warn("MCP task status could not be stored or key was revoked")
		} else {
			LogActivity(p.owner, p.KeyID, "execution", p.State, "")
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	p.State = "running"
	// A change to the last item during review should not cause earlier files to
	// move. Still validate each item at commit, since a batch is not atomic.
	if p.Operation != "" && len(p.Items) > 1 && !p.preflightItems(withListingPass(ctx)) {
		p.State = "failed"
		return
	}
	success := 0
	for i, item := range p.Items {
		p.Items[i].State = "running"
		// Persist intent before every side effect. Completed items are saved in
		// this same transition, or in the final transition after the last item.
		if err := advancePlan(p, previous); err != nil {
			p.Items[i].State = "cancelled"
			p.State = "interrupted"
			return
		}
		previous = "running"
		var state string
		if p.Operation == "mkdir" {
			state = executeDirectory(ctx, p, i)
		} else {
			state = executeItem(ctx, p, item)
		}
		p.Items[i].State = state
		if state == "succeeded" {
			success++
		}
		if state == "access_changed" || ctx.Err() != nil || (p.Operation != "" && state != "succeeded") {
			for j := i + 1; j < len(p.Items); j++ {
				p.Items[j].State = "cancelled"
			}
			if state == "relocation_unconfirmed" || state == "mkdir_unconfirmed" {
				p.State = "unconfirmed"
				return
			}
			break
		}
	}
	switch {
	case success == len(p.Items):
		p.State = "succeeded"
	case success > 0:
		p.State = "partial"
	default:
		p.State = "failed"
	}
}

func registerPlanTools(s *sdk.MCPServer) {
	registerOrganizationTools(s)
	registerDirectoryTool(s)
	s.AddTool(mcp.NewTool("fs_plan_copy",
		mcp.WithDescription("Propose copying 1-10 files (16 MiB each, 64 MiB total) without overwrite. No file is written until the owner approves in AList Manage > MCP > Review tasks. Server relays all copies."),
		mcp.WithArray("sources", mcp.Required(), mcp.WithStringItems()),
		mcp.WithString("dst_dir", mcp.Required(), mcp.Description("Existing authorized directory on Local, Amazon S3, BaiduNetdisk, AliyundriveOpen, Onedrive or OnedriveAPP. 115 is source-only. Cloud drives other than S3 require nonempty files.")),
	), toolHandlerWithAuth(planWrite))
	s.AddTool(mcp.NewTool("fs_plan_text",
		mcp.WithDescription("Propose a new UTF-8 .txt or .md file up to 16 KiB. The owner reviews the exact content in AList Manage > MCP > Review tasks before creation. Never overwrites."),
		mcp.WithString("path", mcp.Required()), mcp.WithString("text", mcp.Required()),
	), toolHandlerWithAuth(planWrite))
	s.AddTool(mcp.NewTool("fs_task_status",
		mcp.WithDescription("Check a proposed operation using its task_id. Pending means awaiting owner approval. Only succeeded items are confirmed complete. An unconfirmed or interrupted operation may already have changed the file. Never resubmit it automatically."),
		mcp.WithBoolean("verify", mcp.Description("For an unconfirmed or interrupted rename, move or sort, inspect both paths once without writing. The optional verification describes current observations, not proof of execution. Only at_source and at_target match a stable file ID. Ask the owner to check ambiguous results. Default false.")),
		mcp.WithReadOnlyHintAnnotation(true), mcp.WithString("task_id", mcp.Required()),
	), toolHandlerWithAuth(planStatus))
}

func planWrite(ctx context.Context, u *model.User, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx = withListingPass(ctx)
	key := identity(ctx)
	if key == nil || policy(ctx) == nil || !permittedTool(ctx, req.Params.Name) {
		return toolError("FORBIDDEN")
	}
	p := Plan{owner: u.ID, KeyID: key.ID, policyJSON: key.PolicyJSON, revision: key.Revision, State: "pending"}
	var resolve proposalRule
	switch req.Params.Name {
	case "fs_plan_mkdir":
		p.Operation = "mkdir"
		if failure := p.planDirectories(ctx, u, req); failure != "" {
			return toolError(failure)
		}
		return finishPlan(ctx, p, key)
	case "fs_plan_rename", "fs_plan_move", "fs_plan_organize":
		p.Operation = strings.TrimPrefix(req.Params.Name, "fs_plan_")
		var failure string
		_, hasRules := req.GetArguments()["rules"]
		_, hasRule := req.GetArguments()["rule"]
		monthly, _ := req.GetArguments()["by_month"].(bool)
		if v, present := req.GetArguments()["by_month"]; present {
			if _, valid := v.(bool); !valid || p.Operation != "organize" {
				return toolError("INVALID_MONTH_OPTION")
			}
		}
		_, singleBase := req.GetArguments()["dst_dir"]
		if p.Operation == "organize" && singleBase {
			if !monthly || len(req.GetArguments()) != 3 {
				return toolError("INVALID_FOLDERS")
			}
			p.Items, failure = organizationItems(req, "move")
		} else if hasRules || hasRule {
			p.Items, resolve, failure = parseRuleProposal(req, p.Operation)
		} else {
			p.Items, failure = organizationItems(req, p.Operation)
		}
		if failure != "" {
			return toolError(failure)
		}
		if monthly {
			resolve = monthlyRule(resolve)
		}
	case "fs_plan_copy":
		sources, err := req.RequireStringSlice("sources")
		dir := req.GetString("dst_dir", "")
		if err != nil || len(sources) < 1 || len(sources) > 10 || !safePlanPath(dir) {
			return toolError("INVALID_COPY")
		}
		p.Relay = true
		for _, s := range sources {
			if !safePlanPath(s) {
				return toolError("INVALID_PATH")
			}
			p.Items = append(p.Items, PlanItem{Source: s, Target: path.Join(dir, path.Base(s))})
		}
	case "fs_plan_text":
		target := req.GetString("path", "")
		body, err := req.RequireString("text")
		if err != nil || !safePlanPath(target) || !slices.Contains([]string{"txt", "md"}, utils.Ext(target)) || len(body) == 0 || len(body) > maxPlanText || !utf8.ValidString(body) || strings.ContainsRune(body, 0) {
			return toolError("INVALID_TEXT_OR_PATH")
		}
		p.Text = body
		p.Items = []PlanItem{{Target: target, Size: int64(len(body))}}
	default:
		return toolError("FORBIDDEN")
	}
	for i, item := range p.Items {
		var check PlanItem
		if resolve != nil {
			check = p.inspectRuleItem(ctx, u, item, resolve, i)
		} else {
			check, _, _ = p.inspect(ctx, u, item)
		}
		for j := 0; j < i; j++ {
			sameTarget := check.Target != "" && strings.EqualFold(p.Items[j].Target, check.Target)
			if sameTarget || (p.Operation != "" && strings.EqualFold(p.Items[j].Source, item.Source)) {
				check.State = "conflict"
				p.Items[j].State = "conflict"
			}
		}
		p.Items[i] = check
		if check.Size >= 0 && (p.Operation != "" || check.Size <= maxPlanFile) {
			if check.Size > (1<<53)-1-p.Bytes {
				return toolError("BATCH_SIZE_LIMIT")
			}
			p.Bytes += check.Size
		}
		if check.State != "ready" {
			p.State = "blocked"
		}
	}
	return finishPlan(ctx, p, key)
}

func finishPlan(ctx context.Context, p Plan, key *model.MCPKey) (*mcp.CallToolResult, error) {
	if ctx.Err() != nil {
		return toolError("TIMEOUT")
	}
	if p.Operation == "" && p.Bytes > maxPlanBytes {
		return toolError("BATCH_SIZE_LIMIT")
	}
	if p.State == "pending" {
		p.ID = rand.Text()
		p.Created = time.Now().UTC().Truncate(time.Millisecond)
		p.Expires = p.Created.Add(10 * time.Minute)
		if key.ExpiresAt != nil && key.ExpiresAt.Before(p.Expires) {
			p.Expires = key.ExpiresAt.UTC().Truncate(time.Millisecond)
		}
		if err := savePlan(p); err != nil {
			if errors.Is(err, db.ErrReviewLimit) {
				return toolError("TOO_MANY_PLANS")
			}
			return toolError("REVIEW_STORE_UNAVAILABLE")
		}
	} else {
		// A blocked preview never enters the review queue.
		preview := map[string]any{
			"state": p.State, "operation": p.Operation, "items": p.Items, "total_bytes": p.Bytes, "server_relay": p.Relay,
		}
		if p.Operation == "organize" && policy(ctx).RequestMkdir {
			if requests := folderRequests(p.Items); len(requests) > 0 {
				preview["mkdir_requests"] = requests
			}
		}
		return mcp.NewToolResultStructuredOnly(preview), nil
	}
	p.Text = ""
	return mcp.NewToolResultStructuredOnly(p), nil
}

func planStatus(ctx context.Context, u *model.User, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id := req.GetString("task_id", "")
	key := identity(ctx)
	if key == nil {
		return toolError("TASK_NOT_FOUND")
	}
	p, ok := getPlan(u.ID, key.ID, id)
	if !ok || p.revision != key.Revision {
		return toolError("TASK_NOT_FOUND")
	}
	p.Text = ""
	if req.GetBool("verify", false) && p.uncertainItem() >= 0 {
		v, available := p.verifyRelocation(ctx)
		if !available || !p.statusVisible(ctx) {
			return toolError("VERIFICATION_UNAVAILABLE")
		}
		return mcp.NewToolResultStructuredOnly(struct {
			Plan
			Verification RelocationCheck `json:"verification"`
		}{p, v}), nil
	}
	if !p.statusVisible(ctx) {
		return toolError("TASK_NOT_FOUND")
	}
	return mcp.NewToolResultStructuredOnly(p), nil
}
