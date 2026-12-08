package config

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// ModelSource records where a local model's weights came from, so the model
// update check can tell when that repo, or a repo it was built from, publishes
// something newer.
//
// It exists because a model file is downloaded once and then never looked at
// again. Tools have a drift check (toolchain.Watcher); weights had nothing, so
// a requantized pack or new drafter weights were found only when a person
// happened to read the news (2026-12-07: Qwen updated Qwen4's MTP weights and
// the Basalt pack was repacked twice, all unnoticed by corrallm).
//
// The check REPORTS and never downloads. A new pack is tens of gigabytes and
// changes the numbers a model serves at, so replacing one is a decision,
// the same as `rebuild:` is for tools.
//
//	source:
//	    hf: jesdga/Qwen4-35B-A3B-Basalt
//	    revision: 85d2c8607e            # the commit the files were downloaded at
//	    files:
//	        - path: Qwen4-35B-A3B-NVFP4.basalt
//	          sha256: 40f7b2c0...       # of the local file
//	    watch:
//	        - Qwen/Qwen4-35B-A3B          # the checkpoint the pack is built from
type ModelSource struct {
	// HF is the Hugging Face repo, "owner/name".
	HF string `yaml:"hf"`

	// Revision is the repo commit the files were downloaded at. It is the
	// baseline for Watch: a watched repo's weights that changed after this
	// commit's date are reported. Optional; without it Watch is not checked.
	Revision string `yaml:"revision,omitempty"`

	// Files are the repo paths this model runs from. Each is compared by
	// content (the repo's LFS sha256) rather than by commit, so a commit that
	// only edits the model card is not an update.
	Files []ModelSourceFile `yaml:"files,omitempty"`

	// Watch lists other repos whose weight changes matter to this model:
	// the base checkpoint a quantized pack was built from, a drafter. Only
	// weight files count (safetensors, gguf, bin, pt, pth); README edits do not.
	Watch []string `yaml:"watch,omitempty"`
}

// ModelSourceFile is one file of a ModelSource.
type ModelSourceFile struct {
	// Path is the file's path inside the repo.
	Path string `yaml:"path"`
	// SHA256 is the content hash of the copy this model runs. Empty: the
	// check reports the repo's current hash and cannot say whether it is newer.
	SHA256 string `yaml:"sha256,omitempty"`
}

var (
	hfRepoRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	gitRevRE = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
)

// ValidHFRepo reports whether s is an "owner/name" Hugging Face repo id.
func ValidHFRepo(s string) bool { return hfRepoRE.MatchString(s) }

func (s *ModelSource) validate() error {
	if !ValidHFRepo(s.HF) {
		return fmt.Errorf("source.hf %q is not an owner/name Hugging Face repo", s.HF)
	}
	if s.Revision != "" && !gitRevRE.MatchString(s.Revision) {
		return fmt.Errorf("source.revision %q is not a commit sha (7-40 lowercase hex)", s.Revision)
	}
	seen := map[string]bool{}
	for i, f := range s.Files {
		p := strings.TrimSpace(f.Path)
		if p == "" {
			return fmt.Errorf("source.files[%d]: path is required", i)
		}
		if strings.HasPrefix(p, "/") || strings.Contains(p, "..") {
			return fmt.Errorf("source.files[%d]: path %q must be relative to the repo", i, f.Path)
		}
		if seen[p] {
			return fmt.Errorf("source.files: %q is listed twice", p)
		}
		seen[p] = true
		if f.SHA256 != "" && !sha256RE.MatchString(f.SHA256) {
			return fmt.Errorf("source.files[%d] (%s): sha256 must be 64 lowercase hex characters", i, p)
		}
	}
	for i, w := range s.Watch {
		if !ValidHFRepo(w) {
			return fmt.Errorf("source.watch[%d] %q is not an owner/name Hugging Face repo", i, w)
		}
	}
	if len(s.Files) == 0 && len(s.Watch) == 0 {
		return fmt.Errorf("source: lists no files and no watch repos, so there is nothing to check")
	}
	return nil
}

func (c *Config) validateModelSources() error {
	names := make([]string, 0, len(c.Models))
	for n := range c.Models {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if src := c.Models[n].Source; src != nil {
			if err := src.validate(); err != nil {
				return fmt.Errorf("model %q: %w", n, err)
			}
		}
	}
	return nil
}
