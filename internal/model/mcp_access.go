package model

import "slices"

// Access rules cap existing permissions. An absent rule inherits, and a
// scoped rule requires a directory-limited credential, even for admins.
const (
	MCPInherit  = "inherit"
	MCPScoped   = "scoped"
	MCPDisabled = "disabled"
)

type MCPAccessRule struct {
	Quota      MCPQuota `gorm:"embedded;embeddedPrefix:quota_" json:"quota"`
	Kind       string   `gorm:"primaryKey;size:12" json:"kind"`
	SubjectID  uint     `gorm:"primaryKey;autoIncrement:false" json:"subject_id"`
	Revision   uint     `gorm:"not null" json:"revision"`
	Mode       string   `gorm:"size:12;not null" json:"mode"`
	Operations []string `gorm:"serializer:json;type:text" json:"operations"`
}

type MCPAccess struct {
	Quota      MCPQuota `json:"quota"`
	Mode       string   `json:"mode"`
	Operations []string `json:"operations"`
}

func DefaultMCPAccess() MCPAccess {
	p := MCPPolicy{Analyze: true, HashLocal: true, ReadText: true, ReadLargeText: true, ReadDocument: true, RequestWrite: true, RequestOrganize: true, RequestMkdir: true}
	return MCPAccess{Mode: MCPInherit, Operations: p.Operations()}
}

func (r MCPAccessRule) Valid() bool {
	if r.Quota.PerMinute > MaxMCPCalls || r.Quota.PerDay > MaxMCPCalls {
		return false
	}
	switch r.Mode {
	case MCPDisabled, MCPInherit:
		return len(r.Operations) == 0
	case MCPScoped:
		ops := r.Operations
		allowed := DefaultMCPAccess().Operations
		if !slices.Contains(ops, "browse") || len(ops) > len(allowed) ||
			slices.Contains(ops, "read_large_text") && !slices.Contains(ops, "read_text") ||
			slices.Contains(ops, "hash_local") && !slices.Contains(ops, "analyze") {
			return false
		}
		for i, op := range ops {
			if !slices.Contains(allowed, op) || slices.Contains(ops[:i], op) {
				return false
			}
		}
		return true
	}
	return false
}

func (a *MCPAccess) Intersect(r MCPAccessRule) {
	a.Quota.Intersect(r.Quota)
	if a.Mode == MCPDisabled {
		return
	}
	if !r.Valid() || r.Mode == MCPDisabled {
		a.Mode = MCPDisabled
		a.Operations = []string{}
	} else if r.Mode == MCPScoped {
		a.Mode = MCPScoped
		a.Operations = slices.DeleteFunc(a.Operations, func(op string) bool { return !slices.Contains(r.Operations, op) })
	}
}

func (a MCPAccess) Allows(version int) bool {
	return a.Mode == MCPInherit && version == 0 || (a.Mode == MCPInherit || a.Mode == MCPScoped) && version == 1 && slices.Contains(a.Operations, "browse")
}

func (a MCPAccess) Restrict(p *MCPPolicy) {
	allowed := func(op string) bool { return slices.Contains(a.Operations, op) }
	p.ReadText = p.ReadText && allowed("read_text")
	p.ReadLargeText = p.ReadLargeText && p.ReadText && allowed("read_large_text")
	p.ReadDocument = p.ReadDocument && allowed("read_document")
	p.Analyze = p.Analyze && allowed("analyze")
	p.HashLocal = p.HashLocal && p.Analyze && allowed("hash_local")
	p.RequestWrite = p.RequestWrite && allowed("request_write")
	p.RequestMkdir = p.RequestMkdir && allowed("request_mkdir")
	p.RequestOrganize = p.RequestOrganize && allowed("request_organize")
}
