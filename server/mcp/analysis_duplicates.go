package mcp

import (
	"cmp"
	"context"
	"encoding/hex"
	"path"
	"slices"
	"strings"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
)

var analysisHashes = [...]*utils.HashType{utils.SHA256, utils.SHA1, utils.MD5}
var evidenceNames = [...]string{"sha256", "sha1", "md5", "360_fhash", "name_size"}

const nameEvidence = len(evidenceNames) - 1

type fileDigests [nameEvidence]string

func providerDigests(file model.Obj, driver string) fileDigests {
	var values fileDigests
	for i, algorithm := range analysisHashes {
		raw := file.GetHash().GetHash(algorithm)
		if len(raw) != algorithm.Width || strings.Trim(raw, "0") == "" {
			continue
		}
		if _, err := hex.DecodeString(raw); err != nil {
			continue
		}
		// A 360 fhash may describe chunks instead of the original bytes. Do
		// not compare it to another provider's whole-file SHA-1.
		if driver == "360AIYunPan" && algorithm == utils.SHA1 {
			i = nameEvidence - 1
		}
		values[i] = strings.ToLower(raw)
	}
	return values
}

type matchKey struct {
	size      int64
	algorithm int
	value     string
}

type duplicateGroup struct {
	Basis     string          `json:"basis"`
	Size      int64           `json:"file_bytes"`
	Count     int             `json:"count"`
	Cross     bool            `json:"cross_storage"`
	Candidate bool            `json:"candidate_only"`
	Files     []*analyzedFile `json:"files"`
	Truncated bool            `json:"files_truncated"`
	rank      int
}

// Do not promote a name coincidence or a matching weaker digest if another
// comparable digest contradicts it.
func consistent(group []*analyzedFile) bool {
	var seen fileDigests
	for _, f := range group {
		for j, v := range f.hashes {
			if v == "" {
				continue
			}
			if seen[j] != "" && seen[j] != v {
				return false
			}
			seen[j] = v
		}
	}
	return true
}

// If a size bucket has no common algorithm, an empty match list cannot
// rule out copies under different names on providers with unlike digests.
func commonDigest(group []*analyzedFile) bool {
	for i := range group[0].hashes {
		if !slices.ContainsFunc(group, func(f *analyzedFile) bool { return f.hashes[i] == "" }) {
			return true
		}
	}
	return false
}

func spansMounts(group []*analyzedFile) bool {
	return slices.ContainsFunc(group, func(f *analyzedFile) bool { return f.mount != group[0].mount })
}

func (s *fileScan) duplicates(ctx context.Context, u *model.User, out map[string]any, o analysisOptions) {
	sizes := map[int64][]*analyzedFile{}
	for i := range s.files {
		f := &s.files[i]
		if f.Size > 0 && f.Size >= o.minimum {
			sizes[f.Size] = append(sizes[f.Size], f)
		}
	}
	var files []*analyzedFile
	for _, batch := range sizes {
		if len(batch) > 1 && (!o.crossOnly || spansMounts(batch)) {
			files = append(files, batch...)
		}
	}
	slices.SortFunc(files, func(a, b *analyzedFile) int {
		if n := cmp.Compare(a.Size, b.Size); n != 0 {
			return n
		}
		return strings.Compare(a.Path, b.Path)
	})
	if o.verify {
		out["local_verification"] = s.verifyLocalFiles(ctx, u, files)
	}
	incomparable := 0
	for _, batch := range sizes {
		if len(batch) > 1 && (!o.crossOnly || spansMounts(batch)) && !commonDigest(batch) {
			incomparable++
		}
	}
	if incomparable > 0 {
		s.partial("no_common_hash")
	}
	out["size_groups_without_common_hash"] = incomparable
	index := map[matchKey][]*analyzedFile{}
	missing := 0
	for _, f := range files {
		if f.hashes == (fileDigests{}) {
			missing++
		}
		for i, v := range f.hashes {
			if v == "" {
				continue
			}
			k := matchKey{f.Size, i, v}
			index[k] = append(index[k], f)
		}
		if o.candidates {
			k := matchKey{f.Size, nameEvidence, strings.ToLower(path.Base(f.Path))}
			index[k] = append(index[k], f)
		}
	}
	out["files_without_hash"] = missing
	out["same_size_files"] = len(files)
	groups := make([]duplicateGroup, 0)
	// Order by evidence strength. A group completely represented by a stronger
	// digest is redundant. Distinct, partially overlapping evidence can remain.
	previous := map[*analyzedFile]int{}
	for rank, basis := range evidenceNames {
		for k, members := range index {
			if k.algorithm != rank || len(members) < 2 {
				continue
			}
			cross := spansMounts(members)
			if o.crossOnly && !cross {
				continue
			}
			if !consistent(members) {
				continue
			}
			first := previous[members[0]]
			if first != 0 && !slices.ContainsFunc(members, func(f *analyzedFile) bool { return previous[f] != first }) {
				continue
			}
			for _, f := range members {
				previous[f] = len(groups) + 1
			}
			groups = append(groups, duplicateGroup{Basis: basis, Size: k.size, Count: len(members), Files: members, Cross: cross, Candidate: rank == nameEvidence, rank: rank})
		}
	}
	slices.SortFunc(groups, func(a, b duplicateGroup) int {
		if a.Candidate != b.Candidate {
			if a.Candidate {
				return 1
			}
			return -1
		}
		if n := cmp.Compare(b.Size, a.Size); n != 0 {
			return n
		}
		if n := cmp.Compare(b.Count, a.Count); n != 0 {
			return n
		}
		if n := cmp.Compare(a.rank, b.rank); n != 0 {
			return n
		}
		return strings.Compare(a.Files[0].Path, b.Files[0].Path)
	})
	out["matching_groups"] = len(groups)
	out["has_more"] = len(groups) > o.limit
	groups = groups[:min(o.limit, len(groups))]
	// Bound total tool output while retaining at least two examples per group.
	for i := range groups {
		g := &groups[i]
		shown := min(10, 90/len(groups))
		if g.Count > shown {
			if g.Cross && !spansMounts(g.Files[:shown]) {
				j := slices.IndexFunc(g.Files, func(f *analyzedFile) bool { return f.mount != g.Files[0].mount })
				g.Files[shown-1] = g.Files[j]
			}
			g.Files = g.Files[:shown]
			g.Truncated = true
		}
	}
	out["groups"] = groups
}
